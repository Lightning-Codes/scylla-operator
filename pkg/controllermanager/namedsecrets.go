// Copyright (c) 2026 ScyllaDB.

package controllermanager

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/scylladb/scylla-operator/pkg/controllerhelpers"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubeinformers "k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

var secretGroupKind = corev1.SchemeGroupVersion.WithKind("Secret").GroupKind()

// namedSecretCache serves Secrets from one informer per exact Secret name and every other kind from the shared
// cache. Each informer lists and watches a single namespace with a metadata.name field selector, which the API server
// authorizes against RBAC resourceNames. This lets the operator run without access to every Secret in the cluster,
// which the shared cache's cluster-wide Secret informer requires.
//
// The informers are client-go informers so that the controllers not migrated to controller-runtime can build typed
// listers over them (see SecretSources); controller-runtime's namespace-restricted caches hand out informers they
// can't. Every named Secret is watched once in the process.
//
// Read-your-writes consistency for Secrets holds per informer: a read waits until some named informer has observed a
// resource version at or past the write, which an unrelated Secret's informer can reach first. controller-runtime's
// own multi-namespace cache composes informers the same way.
type namedSecretCache struct {
	cache.Cache

	scheme *runtime.Scheme

	keys      []types.NamespacedName
	informers map[types.NamespacedName]toolscache.SharedIndexInformer
	factories []kubeinformers.SharedInformerFactory
	sources   controllerhelpers.SecretSources

	secretInformer *namedSecretInformer
	started        atomic.Bool
}

var _ cache.Cache = &namedSecretCache{}

func newNamedSecretCache(
	base cache.Cache,
	scheme *runtime.Scheme,
	kubeClient kubernetes.Interface,
	resyncPeriod time.Duration,
	names []types.NamespacedName,
) (*namedSecretCache, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf("exact-name Secret watches need at least one Secret name")
	}

	keys := slices.Clone(names)
	slices.SortFunc(keys, func(a, b types.NamespacedName) int {
		return strings.Compare(a.String(), b.String())
	})
	keys = slices.Compact(keys)
	if len(keys) != len(names) {
		return nil, fmt.Errorf("exact-name Secret watches got duplicate Secret names")
	}

	c := &namedSecretCache{
		Cache:     base,
		scheme:    scheme,
		keys:      keys,
		informers: make(map[types.NamespacedName]toolscache.SharedIndexInformer, len(keys)),
	}

	informers := make([]toolscache.SharedIndexInformer, 0, len(keys))
	for _, key := range keys {
		selector := fields.OneTermEqualSelector("metadata.name", key.Name).String()
		factory := kubeinformers.NewSharedInformerFactoryWithOptions(
			kubeClient,
			resyncPeriod,
			kubeinformers.WithNamespace(key.Namespace),
			kubeinformers.WithTweakListOptions(func(options *metav1.ListOptions) {
				options.FieldSelector = selector
			}),
		)
		secretInformer := factory.Core().V1().Secrets()
		// Requesting the informer registers it with the factory, so that Start starts it.
		informer := secretInformer.Informer()

		c.informers[key] = informer
		c.factories = append(c.factories, factory)
		c.sources = append(c.sources, secretInformer)
		informers = append(informers, informer)
	}
	c.secretInformer = newNamedSecretInformer(informers)

	return c, nil
}

// SecretSources returns the per-name informers for the controllers that read Secrets through typed listers.
func (c *namedSecretCache) SecretSources() controllerhelpers.SecretSources {
	return c.sources
}

func (c *namedSecretCache) isSecret(obj runtime.Object) (bool, error) {
	gvk, err := apiutil.GVKForObject(obj, c.scheme)
	if err != nil {
		return false, err
	}

	return gvk.GroupKind() == secretGroupKind, nil
}

func (c *namedSecretCache) isSecretList(list client.ObjectList) (bool, error) {
	gvk, err := apiutil.GVKForObject(list, c.scheme)
	if err != nil {
		return false, err
	}

	return gvk.Group == secretGroupKind.Group && strings.TrimSuffix(gvk.Kind, "List") == secretGroupKind.Kind, nil
}

// waitForSync waits for informer to sync once the cache has started, like the shared cache does for its reads.
func (c *namedSecretCache) waitForSync(ctx context.Context, informer toolscache.SharedIndexInformer) error {
	if !c.started.Load() {
		return &cache.ErrCacheNotStarted{}
	}

	if !toolscache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
		return fmt.Errorf("can't wait for Secret informer to sync: %w", ctx.Err())
	}

	return nil
}

func (c *namedSecretCache) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	isSecret, err := c.isSecret(obj)
	if err != nil {
		return err
	}
	if !isSecret {
		return c.Cache.Get(ctx, key, obj, opts...)
	}

	secret, ok := obj.(*corev1.Secret)
	if !ok {
		return fmt.Errorf("exact-name Secret watches serve typed Secrets only, not %T", obj)
	}

	informer, ok := c.informers[key]
	if !ok {
		return apierrors.NewNotFound(corev1.Resource("secrets"), key.Name)
	}

	err = c.waitForSync(ctx, informer)
	if err != nil {
		return err
	}

	item, exists, err := informer.GetIndexer().GetByKey(key.String())
	if err != nil {
		return fmt.Errorf("can't get Secret %q from cache: %w", key, err)
	}
	if !exists {
		return apierrors.NewNotFound(corev1.Resource("secrets"), key.Name)
	}

	cached, ok := item.(*corev1.Secret)
	if !ok {
		return fmt.Errorf("cache holds %T for Secret %q", item, key)
	}

	*secret = corev1.Secret{}
	cached.DeepCopyInto(secret)
	secret.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))

	return nil
}

func (c *namedSecretCache) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	isSecretList, err := c.isSecretList(list)
	if err != nil {
		return err
	}
	if !isSecretList {
		return c.Cache.List(ctx, list, opts...)
	}

	secretList, ok := list.(*corev1.SecretList)
	if !ok {
		return fmt.Errorf("exact-name Secret watches serve typed Secret lists only, not %T", list)
	}

	listOpts := client.ListOptions{}
	listOpts.ApplyOptions(opts)

	if len(listOpts.Continue) != 0 {
		return fmt.Errorf("continue list option is not supported by the cache")
	}

	labelSelector := labels.Everything()
	if listOpts.LabelSelector != nil {
		labelSelector = listOpts.LabelSelector
	}

	fieldSelector := fields.Everything()
	if listOpts.FieldSelector != nil {
		fieldSelector = listOpts.FieldSelector
		for _, requirement := range fieldSelector.Requirements() {
			if requirement.Field != "metadata.name" && requirement.Field != "metadata.namespace" {
				return fmt.Errorf("exact-name Secret watches support field selectors on metadata.name and metadata.namespace only, not %q", requirement.Field)
			}
		}
	}

	var items []corev1.Secret
	for _, key := range c.keys {
		if len(listOpts.Namespace) != 0 && key.Namespace != listOpts.Namespace {
			continue
		}

		informer := c.informers[key]
		err = c.waitForSync(ctx, informer)
		if err != nil {
			return err
		}

		for _, item := range informer.GetIndexer().List() {
			cached, ok := item.(*corev1.Secret)
			if !ok {
				return fmt.Errorf("cache holds %T for Secret %q", item, key)
			}

			if !labelSelector.Matches(labels.Set(cached.Labels)) {
				continue
			}

			if !fieldSelector.Matches(fields.Set{"metadata.name": cached.Name, "metadata.namespace": cached.Namespace}) {
				continue
			}

			items = append(items, *cached.DeepCopy())
		}
	}

	if listOpts.Limit > 0 && int64(len(items)) > listOpts.Limit {
		items = items[:listOpts.Limit]
	}

	secretList.ListMeta = metav1.ListMeta{}
	secretList.Items = items
	secretList.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("SecretList"))

	return nil
}

func (c *namedSecretCache) getSecretInformer(ctx context.Context, opts ...cache.InformerGetOption) (cache.Informer, error) {
	getOpts := cache.InformerGetOptions{}
	for _, opt := range opts {
		opt(&getOpts)
	}

	// Like the shared cache, block until synced only once started; an informer requested before is only handed out.
	if c.started.Load() && ptr.Deref(getOpts.BlockUntilSynced, true) {
		if !toolscache.WaitForCacheSync(ctx.Done(), c.secretInformer.HasSynced) {
			return nil, fmt.Errorf("can't wait for Secret informers to sync: %w", ctx.Err())
		}
	}

	return c.secretInformer, nil
}

func (c *namedSecretCache) GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error) {
	isSecret, err := c.isSecret(obj)
	if err != nil {
		return nil, err
	}
	if !isSecret {
		return c.Cache.GetInformer(ctx, obj, opts...)
	}

	return c.getSecretInformer(ctx, opts...)
}

func (c *namedSecretCache) GetInformerForKind(ctx context.Context, gvk schema.GroupVersionKind, opts ...cache.InformerGetOption) (cache.Informer, error) {
	if gvk.GroupKind() != secretGroupKind {
		return c.Cache.GetInformerForKind(ctx, gvk, opts...)
	}

	return c.getSecretInformer(ctx, opts...)
}

func (c *namedSecretCache) RemoveInformer(ctx context.Context, obj client.Object) error {
	isSecret, err := c.isSecret(obj)
	if err != nil {
		return err
	}
	if !isSecret {
		return c.Cache.RemoveInformer(ctx, obj)
	}

	return fmt.Errorf("exact-name Secret informers can't be removed")
}

func (c *namedSecretCache) IndexField(ctx context.Context, obj client.Object, field string, extractValue client.IndexerFunc) error {
	isSecret, err := c.isSecret(obj)
	if err != nil {
		return err
	}
	if !isSecret {
		return c.Cache.IndexField(ctx, obj, field, extractValue)
	}

	return fmt.Errorf("exact-name Secret watches don't support field indexes")
}

// Start starts the per-name informers and the shared cache, and blocks until ctx is done.
func (c *namedSecretCache) Start(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	for _, factory := range c.factories {
		factory.Start(ctx.Done())
	}
	c.started.Store(true)

	err := c.Cache.Start(ctx)

	// Shutdown waits for the informers, which stop only once their stop channel is closed.
	cancel()
	for _, factory := range c.factories {
		factory.Shutdown()
	}

	return err
}

func (c *namedSecretCache) WaitForCacheSync(ctx context.Context) bool {
	synced := c.Cache.WaitForCacheSync(ctx)

	if !toolscache.WaitForCacheSync(ctx.Done(), c.secretInformer.HasSynced) {
		synced = false
	}

	return synced
}

// namedSecretInformer fans event handlers out to the per-name informers.
type namedSecretInformer struct {
	informers []toolscache.SharedIndexInformer
	synced    *doneWhenAll
}

var _ cache.Informer = &namedSecretInformer{}

func newNamedSecretInformer(informers []toolscache.SharedIndexInformer) *namedSecretInformer {
	checkers := make([]toolscache.DoneChecker, 0, len(informers))
	for _, informer := range informers {
		checkers = append(checkers, informer.HasSyncedChecker())
	}

	return &namedSecretInformer{
		informers: informers,
		synced:    newDoneWhenAll("exact-name Secret informers", checkers),
	}
}

func (i *namedSecretInformer) addEventHandler(add func(toolscache.SharedIndexInformer) (toolscache.ResourceEventHandlerRegistration, error)) (toolscache.ResourceEventHandlerRegistration, error) {
	registrations := make([]toolscache.ResourceEventHandlerRegistration, 0, len(i.informers))
	for idx, informer := range i.informers {
		registration, err := add(informer)
		if err != nil {
			// Don't leave the handler on the informers it was added to.
			for j, added := range registrations {
				_ = i.informers[j].RemoveEventHandler(added)
			}
			return nil, fmt.Errorf("can't add event handler to Secret informer %d: %w", idx, err)
		}
		registrations = append(registrations, registration)
	}

	return newNamedSecretRegistration(registrations), nil
}

func (i *namedSecretInformer) AddEventHandler(handler toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	return i.addEventHandler(func(informer toolscache.SharedIndexInformer) (toolscache.ResourceEventHandlerRegistration, error) {
		return informer.AddEventHandler(handler)
	})
}

func (i *namedSecretInformer) AddEventHandlerWithResyncPeriod(handler toolscache.ResourceEventHandler, resyncPeriod time.Duration) (toolscache.ResourceEventHandlerRegistration, error) {
	return i.addEventHandler(func(informer toolscache.SharedIndexInformer) (toolscache.ResourceEventHandlerRegistration, error) {
		return informer.AddEventHandlerWithResyncPeriod(handler, resyncPeriod)
	})
}

func (i *namedSecretInformer) AddEventHandlerWithOptions(handler toolscache.ResourceEventHandler, options toolscache.HandlerOptions) (toolscache.ResourceEventHandlerRegistration, error) {
	return i.addEventHandler(func(informer toolscache.SharedIndexInformer) (toolscache.ResourceEventHandlerRegistration, error) {
		return informer.AddEventHandlerWithOptions(handler, options)
	})
}

func (i *namedSecretInformer) RemoveEventHandler(handle toolscache.ResourceEventHandlerRegistration) error {
	registration, ok := handle.(*namedSecretRegistration)
	if !ok {
		return fmt.Errorf("registration %T wasn't returned by the exact-name Secret informer", handle)
	}

	for idx, informer := range i.informers {
		err := informer.RemoveEventHandler(registration.registrations[idx])
		if err != nil {
			return err
		}
	}

	return nil
}

func (i *namedSecretInformer) AddIndexers(indexers toolscache.Indexers) error {
	for _, informer := range i.informers {
		err := informer.AddIndexers(indexers)
		if err != nil {
			return err
		}
	}

	return nil
}

func (i *namedSecretInformer) HasSynced() bool {
	for _, informer := range i.informers {
		if !informer.HasSynced() {
			return false
		}
	}

	return true
}

func (i *namedSecretInformer) HasSyncedChecker() toolscache.DoneChecker {
	return i.synced
}

func (i *namedSecretInformer) IsStopped() bool {
	for _, informer := range i.informers {
		if !informer.IsStopped() {
			return false
		}
	}

	return true
}

type namedSecretRegistration struct {
	registrations []toolscache.ResourceEventHandlerRegistration
	synced        *doneWhenAll
}

var _ toolscache.ResourceEventHandlerRegistration = &namedSecretRegistration{}

func newNamedSecretRegistration(registrations []toolscache.ResourceEventHandlerRegistration) *namedSecretRegistration {
	checkers := make([]toolscache.DoneChecker, 0, len(registrations))
	for _, registration := range registrations {
		checkers = append(checkers, registration.HasSyncedChecker())
	}

	return &namedSecretRegistration{
		registrations: registrations,
		synced:        newDoneWhenAll("exact-name Secret event handler", checkers),
	}
}

func (r *namedSecretRegistration) HasSynced() bool {
	for _, registration := range r.registrations {
		if !registration.HasSynced() {
			return false
		}
	}

	return true
}

func (r *namedSecretRegistration) HasSyncedChecker() toolscache.DoneChecker {
	return r.synced
}

// doneWhenAll is a DoneChecker that completes once all of its checkers have. It waits for them only once asked.
type doneWhenAll struct {
	name     string
	checkers []toolscache.DoneChecker

	once sync.Once
	done chan struct{}
}

var _ toolscache.DoneChecker = &doneWhenAll{}

func newDoneWhenAll(name string, checkers []toolscache.DoneChecker) *doneWhenAll {
	return &doneWhenAll{
		name:     name,
		checkers: checkers,
		done:     make(chan struct{}),
	}
}

func (d *doneWhenAll) Name() string {
	return d.name
}

func (d *doneWhenAll) Done() <-chan struct{} {
	d.once.Do(func() {
		go func() {
			for _, checker := range d.checkers {
				<-checker.Done()
			}
			close(d.done)
		}()
	})

	return d.done
}

// namedSecretWriteGuard refuses writes to Secrets outside the exact-name watches. The operator could never observe
// such a write: the Secret stays missing from its cache, and a read-your-writes List of Secrets would wait for the
// write until one of the watched Secrets happens to change. Refusing it names the Secret to register instead.
type namedSecretWriteGuard struct {
	client.Client

	allowed map[types.NamespacedName]struct{}
}

var _ client.Client = &namedSecretWriteGuard{}

func newNamedSecretWriteGuard(c client.Client, names []types.NamespacedName) *namedSecretWriteGuard {
	allowed := make(map[types.NamespacedName]struct{}, len(names))
	for _, name := range names {
		allowed[name] = struct{}{}
	}

	return &namedSecretWriteGuard{
		Client:  c,
		allowed: allowed,
	}
}

func (g *namedSecretWriteGuard) checkKey(gvk schema.GroupVersionKind, key types.NamespacedName) error {
	if gvk.GroupKind() != secretGroupKind {
		return nil
	}

	_, ok := g.allowed[key]
	if !ok {
		return apierrors.NewForbidden(
			corev1.Resource("secrets"),
			key.Name,
			fmt.Errorf("the operator doesn't watch Secret %q, register it with --local-secret-name", key),
		)
	}

	return nil
}

func (g *namedSecretWriteGuard) check(obj client.Object) error {
	gvk, err := apiutil.GVKForObject(obj, g.Scheme())
	if err != nil {
		return err
	}

	return g.checkKey(gvk, client.ObjectKeyFromObject(obj))
}

func (g *namedSecretWriteGuard) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	err := g.check(obj)
	if err != nil {
		return err
	}

	return g.Client.Create(ctx, obj, opts...)
}

func (g *namedSecretWriteGuard) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	err := g.check(obj)
	if err != nil {
		return err
	}

	return g.Client.Update(ctx, obj, opts...)
}

func (g *namedSecretWriteGuard) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	err := g.check(obj)
	if err != nil {
		return err
	}

	return g.Client.Patch(ctx, obj, patch, opts...)
}

func (g *namedSecretWriteGuard) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	err := g.check(obj)
	if err != nil {
		return err
	}

	return g.Client.Delete(ctx, obj, opts...)
}

func (g *namedSecretWriteGuard) DeleteAllOf(ctx context.Context, obj client.Object, opts ...client.DeleteAllOfOption) error {
	gvk, err := apiutil.GVKForObject(obj, g.Scheme())
	if err != nil {
		return err
	}
	if gvk.GroupKind() == secretGroupKind {
		return apierrors.NewForbidden(corev1.Resource("secrets"), "", fmt.Errorf("deleting a collection of Secrets isn't supported with exact-name Secret watches"))
	}

	return g.Client.DeleteAllOf(ctx, obj, opts...)
}

func (g *namedSecretWriteGuard) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	ac, ok := obj.(interface {
		GetAPIVersion() *string
		GetKind() *string
		GetName() *string
		GetNamespace() *string
	})
	if !ok {
		// Not a typed apply configuration, so not one for a typed Secret either.
		return g.Client.Apply(ctx, obj, opts...)
	}

	gv, err := schema.ParseGroupVersion(ptr.Deref(ac.GetAPIVersion(), ""))
	if err != nil {
		return fmt.Errorf("can't parse apiVersion of apply configuration %T: %w", obj, err)
	}

	err = g.checkKey(gv.WithKind(ptr.Deref(ac.GetKind(), "")), types.NamespacedName{
		Namespace: ptr.Deref(ac.GetNamespace(), ""),
		Name:      ptr.Deref(ac.GetName(), ""),
	})
	if err != nil {
		return err
	}

	return g.Client.Apply(ctx, obj, opts...)
}

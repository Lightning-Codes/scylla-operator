// Copyright (c) 2026 ScyllaDB.

package controllermanager

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scylladb/scylla-operator/pkg/controllerhelpers"
	"github.com/scylladb/scylla-operator/pkg/scheme"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// newNamedSecretClientset serves the Secret list and watch requests of exact-name watches. It fails the test on any
// Secret request that isn't limited to one of names, the way RBAC restricted to those names would refuse it.
func newNamedSecretClientset(t *testing.T, names []types.NamespacedName, secrets ...*corev1.Secret) (*kubefake.Clientset, <-chan *watch.RaceFreeFakeWatcher) {
	t.Helper()

	validate := func(namespace string, fieldSelector string) (types.NamespacedName, bool) {
		name, ok := strings.CutPrefix(fieldSelector, "metadata.name=")
		key := types.NamespacedName{Namespace: namespace, Name: name}
		if !ok || !slices.Contains(names, key) {
			t.Errorf("unexpected Secret request namespace=%q fieldSelector=%q", namespace, fieldSelector)
			return key, false
		}
		return key, true
	}

	client := kubefake.NewClientset()
	client.PrependReactor("list", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		key, ok := validate(action.GetNamespace(), action.(clienttesting.ListAction).GetListRestrictions().Fields.String())
		if !ok {
			return true, nil, apierrors.NewForbidden(corev1.Resource("secrets"), "", errors.New("not a registered Secret"))
		}

		list := &corev1.SecretList{ListMeta: metav1.ListMeta{ResourceVersion: "1"}}
		for _, secret := range secrets {
			if secret.Namespace == key.Namespace && secret.Name == key.Name {
				list.Items = append(list.Items, *secret.DeepCopy())
			}
		}
		return true, list, nil
	})

	watches := make(chan *watch.RaceFreeFakeWatcher, 16)
	client.PrependWatchReactor("secrets", func(action clienttesting.Action) (bool, watch.Interface, error) {
		_, ok := validate(action.GetNamespace(), action.(clienttesting.WatchAction).GetWatchRestrictions().Fields.String())
		if !ok {
			return true, nil, apierrors.NewForbidden(corev1.Resource("secrets"), "", errors.New("not a registered Secret"))
		}

		w := watch.NewRaceFreeFake()
		watches <- w
		return true, w, nil
	})

	return client, watches
}

func startNamedSecretCache(t *testing.T, c *namedSecretCache) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	errCh := make(chan error, 1)
	go func() {
		errCh <- c.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		err := <-errCh
		if err != nil {
			t.Errorf("cache failed: %v", err)
		}
	})

	if !c.WaitForCacheSync(ctx) {
		t.Fatal("exact-name Secret watches failed to sync")
	}

	return ctx
}

func TestNamedSecretCache(t *testing.T) {
	t.Parallel()

	names := []types.NamespacedName{
		{Namespace: "one", Name: "shared"},
		{Namespace: "two", Name: "shared"},
		{Namespace: "one", Name: "absent"},
	}
	kubeClient, _ := newNamedSecretClientset(t, names,
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "one", Name: "shared", Labels: map[string]string{"ring": "one"}}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "two", Name: "shared", Labels: map[string]string{"ring": "two"}}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "one", Name: "unregistered", Labels: map[string]string{"ring": "one"}}},
	)

	c, err := newNamedSecretCache(newUnstartedCache(t, cache.Options{}), scheme.Scheme, kubeClient, 0, names)
	if err != nil {
		t.Fatal(err)
	}

	// Like the shared cache, it refuses reads it can't answer yet.
	err = c.Get(t.Context(), names[0], &corev1.Secret{})
	var notStarted *cache.ErrCacheNotStarted
	if !errors.As(err, &notStarted) {
		t.Fatalf("expected ErrCacheNotStarted before start, got %v", err)
	}

	ctx := startNamedSecretCache(t, c)

	secret := &corev1.Secret{}
	err = c.Get(ctx, types.NamespacedName{Namespace: "two", Name: "shared"}, secret)
	if err != nil {
		t.Fatal(err)
	}
	if secret.Namespace != "two" || secret.Labels["ring"] != "two" || secret.Kind != "Secret" {
		t.Errorf("Get returned the wrong Secret: %#v", secret)
	}

	for _, key := range []types.NamespacedName{
		{Namespace: "one", Name: "absent"},
		{Namespace: "one", Name: "unregistered"},
		{Namespace: "three", Name: "shared"},
	} {
		err = c.Get(ctx, key, &corev1.Secret{})
		if !apierrors.IsNotFound(err) {
			t.Errorf("Get(%s): expected NotFound, got %v", key, err)
		}
	}

	for _, tc := range []struct {
		name     string
		opts     []client.ListOption
		expected []string
	}{
		{
			name:     "everything",
			expected: []string{"one/shared", "two/shared"},
		},
		{
			name:     "namespace",
			opts:     []client.ListOption{client.InNamespace("one")},
			expected: []string{"one/shared"},
		},
		{
			name:     "labels",
			opts:     []client.ListOption{client.MatchingLabels{"ring": "two"}},
			expected: []string{"two/shared"},
		},
		{
			name: "namespace and labels",
			opts: []client.ListOption{client.InNamespace("two"), client.MatchingLabels{"ring": "one"}},
		},
		{
			name:     "name field",
			opts:     []client.ListOption{client.MatchingFields{"metadata.name": "shared"}},
			expected: []string{"one/shared", "two/shared"},
		},
		{
			name:     "limit",
			opts:     []client.ListOption{client.Limit(1)},
			expected: []string{"one/shared"},
		},
	} {
		list := &corev1.SecretList{}
		err = c.List(ctx, list, tc.opts...)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		var got []string
		for _, item := range list.Items {
			got = append(got, item.Namespace+"/"+item.Name)
		}
		if !slices.Equal(got, tc.expected) {
			t.Errorf("%s: expected %v, got %v", tc.name, tc.expected, got)
		}
	}

	err = c.List(ctx, &corev1.SecretList{}, client.MatchingFields{"type": "Opaque"})
	if err == nil {
		t.Error("expected a field selector the watches can't answer to fail")
	}

	// The legacy controllers read the same informers through typed listers.
	sources := c.SecretSources()
	legacy, err := controllerhelpers.NewSecretSources(sources[0], sources[1:]...).Secrets("one").Get("shared")
	if err != nil || legacy.Labels["ring"] != "one" {
		t.Errorf("expected the legacy lister to return one/shared, got %v, %v", legacy, err)
	}

	// controller-runtime watches Secrets through one informer that fans out to the per-name ones.
	informer, err := c.GetInformer(ctx, &corev1.Secret{})
	if err != nil {
		t.Fatal(err)
	}
	var lock sync.Mutex
	var added []string
	registration, err := informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			lock.Lock()
			defer lock.Unlock()
			secret := obj.(*corev1.Secret)
			added = append(added, secret.Namespace+"/"+secret.Name)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-registration.HasSyncedChecker().Done():
	case <-ctx.Done():
		t.Fatal("event handler didn't sync")
	}
	if !registration.HasSynced() {
		t.Error("expected the registration to report synced once done")
	}
	lock.Lock()
	slices.Sort(added)
	if !slices.Equal(added, []string{"one/shared", "two/shared"}) {
		t.Errorf("expected add events for both registered Secrets, got %v", added)
	}
	lock.Unlock()
	err = informer.RemoveEventHandler(registration)
	if err != nil {
		t.Error(err)
	}

	informerForKind, err := c.GetInformerForKind(ctx, corev1.SchemeGroupVersion.WithKind("Secret"))
	if err != nil || informerForKind != informer {
		t.Errorf("expected GetInformerForKind to return the same Secret informer, got %v, %v", informerForKind, err)
	}

	// The manager's client reads Secrets through the cache with read-your-writes consistency, which registers its
	// own handler on the Secret informer and waits for it to sync before the first read.
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Secret"), meta.RESTScopeNamespace)
	rywClient, err := client.New(&rest.Config{Host: "https://api.invalid"}, client.Options{
		Scheme: scheme.Scheme,
		Mapper: mapper,
		Cache: &client.CacheOptions{
			Reader:                          c,
			EnableReadYourWritesConsistency: ptr.To(true),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	secret = &corev1.Secret{}
	err = rywClient.Get(ctx, types.NamespacedName{Namespace: "one", Name: "shared"}, secret)
	if err != nil || secret.Labels["ring"] != "one" {
		t.Errorf("expected the read-your-writes client to get one/shared, got %v, %v", secret, err)
	}
	list := &corev1.SecretList{}
	err = rywClient.List(ctx, list, client.InNamespace("two"))
	if err != nil || len(list.Items) != 1 || list.Items[0].Namespace != "two" {
		t.Errorf("expected the read-your-writes client to list two/shared, got %v, %v", list.Items, err)
	}
}

func TestNamedSecretCache_otherKinds(t *testing.T) {
	t.Parallel()

	names := []types.NamespacedName{{Namespace: "one", Name: "shared"}}
	c, err := newNamedSecretCache(newUnstartedCache(t, cache.Options{}), scheme.Scheme, kubefake.NewClientset(), 0, names)
	if err != nil {
		t.Fatal(err)
	}

	pods, err := c.GetInformer(t.Context(), &corev1.Pod{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pods.(toolscache.SharedIndexInformer); !ok {
		t.Errorf("expected Pods to come from the shared cache, got %T", pods)
	}

	err = c.IndexField(t.Context(), &corev1.Secret{}, "type", func(client.Object) []string { return nil })
	if err == nil {
		t.Error("expected Secret field indexes to be refused")
	}

	err = c.RemoveInformer(t.Context(), &corev1.Secret{})
	if err == nil {
		t.Error("expected removing the Secret informers to be refused")
	}

	_, err = newNamedSecretCache(newUnstartedCache(t, cache.Options{}), scheme.Scheme, kubefake.NewClientset(), 0, append(names, names...))
	if err == nil {
		t.Error("expected duplicate Secret names to be refused")
	}

	_, err = newNamedSecretCache(newUnstartedCache(t, cache.Options{}), scheme.Scheme, kubefake.NewClientset(), 0, nil)
	if err == nil {
		t.Error("expected exact-name Secret watches without names to be refused")
	}
}

// Check the actual reflector requests after a disconnected watch: the reconnect keeps the name's selector and
// resynchronizes the Secret's deletion and replacement.
func TestNamedSecretCache_watchReconnect(t *testing.T) {
	t.Parallel()

	key := types.NamespacedName{Namespace: "one", Name: "certificate"}
	names := []types.NamespacedName{key}
	kubeClient, watches := newNamedSecretClientset(t, names)

	c, err := newNamedSecretCache(newUnstartedCache(t, cache.Options{}), scheme.Scheme, kubeClient, 0, names)
	if err != nil {
		t.Fatal(err)
	}

	events := make(chan string, 10)
	informer, err := c.GetInformer(t.Context(), &corev1.Secret{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { events <- "add:" + string(obj.(*corev1.Secret).UID) },
		UpdateFunc: func(_, obj any) { events <- "update:" + string(obj.(*corev1.Secret).UID) },
		DeleteFunc: func(obj any) { events <- "delete:" + string(obj.(*corev1.Secret).UID) },
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := startNamedSecretCache(t, c)

	nextWatch := func() *watch.RaceFreeFakeWatcher {
		t.Helper()
		select {
		case w := <-watches:
			return w
		case <-ctx.Done():
			t.Fatal("expected a filtered watch")
			return nil
		}
	}
	expect := func(want string) {
		t.Helper()
		select {
		case event := <-events:
			if event != want {
				t.Fatalf("got event %q, want %q", event, want)
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %q", want)
		}
	}

	first := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "initial", ResourceVersion: "2"}}
	w := nextWatch()
	w.Add(first)
	expect("add:initial")

	updated := first.DeepCopy()
	updated.ResourceVersion = "3"
	w.Modify(updated)
	expect("update:initial")

	w.Stop()
	w = nextWatch()
	deleted := updated.DeepCopy()
	deleted.ResourceVersion = "4"
	w.Delete(deleted)
	expect("delete:initial")

	replacement := first.DeepCopy()
	replacement.UID = "replacement"
	replacement.ResourceVersion = "5"
	w.Add(replacement)
	expect("add:replacement")

	secret := &corev1.Secret{}
	err = c.Get(ctx, key, secret)
	if err != nil || secret.UID != replacement.UID {
		t.Fatalf("expected the replacement Secret, got %v, %v", secret.UID, err)
	}
}

func TestNamedSecretWriteGuard(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	names := []types.NamespacedName{{Namespace: "one", Name: "registered"}}
	g := newNamedSecretWriteGuard(ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build(), names)

	registered := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "one", Name: "registered"}}
	err := g.Create(ctx, registered)
	if err != nil {
		t.Fatalf("expected a registered Secret to be created, got %v", err)
	}
	registered.Labels = map[string]string{"updated": "true"}
	err = g.Update(ctx, registered)
	if err != nil {
		t.Fatalf("expected a registered Secret to be updated, got %v", err)
	}
	err = g.Patch(ctx, registered, client.MergeFrom(registered.DeepCopy()))
	if err != nil {
		t.Fatalf("expected a registered Secret to be patched, got %v", err)
	}

	unregistered := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "two", Name: "registered"}}
	err = g.Create(ctx, unregistered)
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "--local-secret-name") {
		t.Fatalf("expected an unregistered Secret to be refused, got %v", err)
	}
	err = g.Delete(ctx, unregistered)
	if !apierrors.IsForbidden(err) {
		t.Fatalf("expected deleting an unregistered Secret to be refused, got %v", err)
	}
	err = g.DeleteAllOf(ctx, &corev1.Secret{}, client.InNamespace("one"))
	if !apierrors.IsForbidden(err) {
		t.Fatalf("expected deleting a collection of Secrets to be refused, got %v", err)
	}

	// Other kinds aren't limited.
	err = g.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "two", Name: "registered"}})
	if err != nil {
		t.Fatalf("expected a ConfigMap to be created, got %v", err)
	}

	err = g.Delete(ctx, registered)
	if err != nil {
		t.Fatalf("expected a registered Secret to be deleted, got %v", err)
	}
}

package operator

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/scylladb/scylla-operator/pkg/genericclioptions"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func TestLocalSecretFlag(t *testing.T) {
	for _, value := range []string{"", "default", "/key", "default/", "invalid.ns/key", "default/key/extra", "default/*", "default/A"} {
		o := NewOperatorOptions(genericclioptions.IOStreams{})
		cmd := &cobra.Command{}
		o.AddFlags(cmd)
		if err := cmd.ParseFlags([]string{"--local-secret-name=" + value}); err != nil {
			t.Fatal(err)
		}
		if _, err := localSecretNames(o.LocalSecretNames); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
	if _, err := localSecretNames([]string{"one/key", "one/key"}); err == nil {
		t.Error("duplicate registration accepted")
	}
}

func TestLocalSecretCaches(t *testing.T) {
	client := fake.NewSimpleClientset()
	shared := informers.NewSharedInformerFactory(client, 0)
	unrestricted, extra := localSecretInformers(client, shared, nil)
	if len(unrestricted) != 1 || len(extra) != 0 || unrestricted[0].Informer().GetIndexer() != shared.Core().V1().Secrets().Informer().GetIndexer() {
		t.Fatal("default mode must reuse the standard informer")
	}

	names, err := localSecretNames([]string{"one/shared", "two/shared", "one/absent"})
	if err != nil {
		t.Fatal(err)
	}
	sources, factories := localSecretInformers(client, shared, names)
	if len(factories) != len(names) || sources.HasSynced() {
		t.Fatal("expected an unsynchronized cache per registered name")
	}
	for i, key := range names[:2] {
		obj := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: map[string]string{"ring": key.Namespace}}}
		if err := sources[i].Informer().GetIndexer().Add(obj); err != nil {
			t.Fatal(err)
		}
	}
	one := labels.SelectorFromSet(labels.Set{"ring": "one"})
	for _, tc := range []struct {
		ns    string
		sel   labels.Selector
		count int
	}{{"", labels.Everything(), 2}, {"", one, 1}, {"one", labels.Everything(), 1}, {"two", one, 0}} {
		var items []*corev1.Secret
		if tc.ns == "" {
			items, err = sources.List(tc.sel)
		} else {
			items, err = sources.Secrets(tc.ns).List(tc.sel)
		}
		if err != nil || len(items) != tc.count {
			t.Errorf("List(%q, %s) returned %d, %v", tc.ns, tc.sel, len(items), err)
		}
	}
	for _, key := range names[:2] {
		obj, err := sources.Secrets(key.Namespace).Get(key.Name)
		if err != nil || obj.Namespace != key.Namespace {
			t.Fatalf("Get(%s) returned wrong namespace or error: %v", key, err)
		}
	}
	for _, key := range []string{"absent", "unregistered"} {
		if _, err := sources.Secrets("one").Get(key); !apierrors.IsNotFound(err) {
			t.Errorf("Get(%s): expected NotFound, got %v", key, err)
		}
	}
}

// Check the actual reflector request after a disconnected watch. Each registered
// name needs its own selector and resource version even within one namespace.
func TestLocalSecretWatchReconnect(t *testing.T) {
	client := fake.NewSimpleClientset()
	ns, name := "one", "certificate"
	validate := func(namespace, selector string) error {
		if namespace != ns || selector != "metadata.name="+name {
			return fmt.Errorf("unexpected Secret request namespace=%q selector=%q", namespace, selector)
		}
		return nil
	}
	client.PrependReactor("list", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		err := validate(action.GetNamespace(), action.(clienttesting.ListAction).GetListRestrictions().Fields.String())
		return true, &corev1.SecretList{ListMeta: metav1.ListMeta{ResourceVersion: "1"}}, err
	})
	watches := make(chan *watch.RaceFreeFakeWatcher, 4)
	client.PrependWatchReactor("secrets", func(action clienttesting.Action) (bool, watch.Interface, error) {
		if err := validate(action.GetNamespace(), action.(clienttesting.WatchAction).GetWatchRestrictions().Fields.String()); err != nil {
			return true, nil, err
		}
		w := watch.NewRaceFreeFake()
		watches <- w
		return true, w, nil
	})
	shared := informers.NewSharedInformerFactory(client, 0)
	keys, err := localSecretNames([]string{ns + "/" + name})
	if err != nil {
		t.Fatal(err)
	}
	sources, factories := localSecretInformers(client, shared, keys)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	events := make(chan string, 10)
	if err := sources.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj interface{}) { events <- "add:" + string(obj.(*corev1.Secret).UID) },
		UpdateFunc: func(_, obj interface{}) { events <- "update:" + string(obj.(*corev1.Secret).UID) },
		DeleteFunc: func(obj interface{}) { events <- "delete:" + string(obj.(*corev1.Secret).UID) },
	}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		for _, f := range factories {
			f.Shutdown()
		}
		shared.Shutdown()
	}()
	shared.Start(ctx.Done())
	for _, f := range factories {
		f.Start(ctx.Done())
	}
	if !cache.WaitForCacheSync(ctx.Done(), sources.HasSynced) {
		t.Fatal("per-name cache failed to synchronize")
	}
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
	first := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: "initial", ResourceVersion: "2"}}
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
	obj, err := sources.Secrets(ns).Get(name)
	if err != nil || obj.UID != replacement.UID {
		t.Fatalf("replacement missing: %v", err)
	}
}

// Copyright (c) 2026 ScyllaDB.

package controllermanager

import (
	"time"

	"github.com/scylladb/scylla-operator/pkg/controllerhelpers"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
)

// localSecretInformers creates one informer per exact Secret name. Each lists and watches a single namespace with a
// metadata.name field selector, which the API server authorizes against RBAC resourceNames.
func localSecretInformers(client kubernetes.Interface, resyncPeriod time.Duration, names []types.NamespacedName) (controllerhelpers.SecretSources, []informers.SharedInformerFactory) {
	var sources controllerhelpers.SecretSources
	var factories []informers.SharedInformerFactory
	for _, key := range names {
		selector := fields.OneTermEqualSelector("metadata.name", key.Name).String()
		factory := informers.NewSharedInformerFactoryWithOptions(client, resyncPeriod, informers.WithNamespace(key.Namespace),
			informers.WithTweakListOptions(func(options *metav1.ListOptions) {
				options.FieldSelector = selector
			}))
		sources = append(sources, factory.Core().V1().Secrets())
		factories = append(factories, factory)
	}
	return sources, factories
}

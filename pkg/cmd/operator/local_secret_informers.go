package operator

import (
	"fmt"
	"strings"

	"github.com/scylladb/scylla-operator/pkg/controllerhelpers"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	apimachineryutilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
)

func localSecretNames(values []string) ([]types.NamespacedName, error) {
	names := make([]types.NamespacedName, 0, len(values))
	seen := make(map[types.NamespacedName]bool, len(values))
	for _, value := range values {
		ns, name, ok := strings.Cut(value, "/")
		if !ok || len(apimachineryutilvalidation.IsDNS1123Label(ns)) != 0 || len(apimachineryutilvalidation.IsDNS1123Subdomain(name)) != 0 {
			return nil, fmt.Errorf("invalid --local-secret-name %q: expected namespace/name", value)
		}
		key := types.NamespacedName{Namespace: ns, Name: name}
		if seen[key] {
			return nil, fmt.Errorf("duplicate --local-secret-name %q", value)
		}
		seen[key] = true
		names = append(names, key)
	}
	return names, nil
}

func localSecretInformers(client kubernetes.Interface, shared informers.SharedInformerFactory, names []types.NamespacedName) (controllerhelpers.SecretSources, []informers.SharedInformerFactory) {
	if len(names) == 0 {
		return controllerhelpers.SecretSources{shared.Core().V1().Secrets()}, nil
	}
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

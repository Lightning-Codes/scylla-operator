package controllerhelpers

import (
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	coreinformers "k8s.io/client-go/informers/core/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

// SecretSources combines disjoint caches. Each informer keeps its own watch
// and resource version, including while its registered Secret is absent.
type SecretSources []coreinformers.SecretInformer

func NewSecretSources(first coreinformers.SecretInformer, rest ...coreinformers.SecretInformer) SecretSources {
	return append(SecretSources{first}, rest...)
}

func (s SecretSources) HasSynced() bool {
	for _, source := range s {
		if !source.Informer().HasSynced() {
			return false
		}
	}
	return true
}

func (s SecretSources) AddEventHandler(handler cache.ResourceEventHandler) error {
	for _, source := range s {
		if _, err := source.Informer().AddEventHandler(handler); err != nil {
			return err
		}
	}
	return nil
}

func (s SecretSources) List(selector labels.Selector) ([]*corev1.Secret, error) {
	var result []*corev1.Secret
	for _, source := range s {
		items, err := source.Lister().List(selector)
		if err != nil {
			return nil, err
		}
		result = append(result, items...)
	}
	return result, nil
}

func (s SecretSources) Secrets(namespace string) corelisters.SecretNamespaceLister {
	if len(s) == 1 {
		return s[0].Lister().Secrets(namespace)
	}
	return namespaceSecrets{sources: s, namespace: namespace}
}

type namespaceSecrets struct {
	sources   SecretSources
	namespace string
}

func (s namespaceSecrets) List(selector labels.Selector) ([]*corev1.Secret, error) {
	var result []*corev1.Secret
	for _, source := range s.sources {
		items, err := source.Lister().Secrets(s.namespace).List(selector)
		if err != nil {
			return nil, err
		}
		result = append(result, items...)
	}
	return result, nil
}

func (s namespaceSecrets) Get(name string) (*corev1.Secret, error) {
	for _, source := range s.sources {
		item, err := source.Lister().Secrets(s.namespace).Get(name)
		if !apierrors.IsNotFound(err) {
			return item, err
		}
	}
	return nil, apierrors.NewNotFound(corev1.Resource("secret"), name)
}

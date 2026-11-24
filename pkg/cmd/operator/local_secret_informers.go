package operator

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	apimachineryutilvalidation "k8s.io/apimachinery/pkg/util/validation"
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

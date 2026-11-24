package operator

import (
	"testing"

	"github.com/scylladb/scylla-operator/pkg/genericclioptions"
	"github.com/spf13/cobra"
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

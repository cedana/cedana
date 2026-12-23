package client

import (
	"strings"
	"testing"

	"github.com/cedana/cedana/pkg/config"
)

func TestShimConfigOmitsCredentials(t *testing.T) {
	saved := config.Global
	t.Cleanup(func() { config.Global = saved })
	config.Global.AWS.Region = "us-test-1"
	config.Global.AWS.AccessKeyID = "AKIA-secret"
	config.Global.AWS.SecretAccessKey = "aws-secret"

	out, err := shimConfig()
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"-secret", "secret_access_key", "access_key_id"} {
		if strings.Contains(string(out), leaked) {
			t.Errorf("shim config contains %q: %s", leaked, out)
		}
	}
	if !strings.Contains(string(out), "us-test-1") {
		t.Errorf("shim config lost non-secret fields: %s", out)
	}
}

package client

import (
	"strings"
	"testing"

	"github.com/cedana/cedana/pkg/config"
)

func TestShimConfigOmitsCredentials(t *testing.T) {
	saved := config.Global
	t.Cleanup(func() { config.Global = saved })
	config.Global.Connection.URL = "https://example.test"
	config.Global.Connection.AuthToken = "tok-secret"
	config.Global.AWS.AccessKeyID = "AKIA-secret"
	config.Global.AWS.SecretAccessKey = "aws-secret"

	out, err := shimConfig()
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"secret", "auth_token", "access_key_id"} {
		if strings.Contains(string(out), leaked) {
			t.Errorf("shim config contains %q: %s", leaked, out)
		}
	}
	if !strings.Contains(string(out), "https://example.test") {
		t.Errorf("shim config lost non-secret fields: %s", out)
	}
}

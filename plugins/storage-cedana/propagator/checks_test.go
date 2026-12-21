package propagator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cedana/cedana/pkg/config"
)

// A refused token and storage that could not answer are told apart.
func TestCheckConfigToken(t *testing.T) {
	for _, c := range []struct {
		status int
		data   string
	}{
		{http.StatusOK, "valid"},
		{http.StatusUnauthorized, "invalid"},
		{http.StatusBadGateway, "unchecked"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
		}))
		saved := config.Global.Connection
		config.Global.Connection = config.Connection{URL: server.URL, AuthToken: "token"}
		components := CheckConfig()(context.Background())
		config.Global.Connection = saved
		server.Close()

		if got := components[len(components)-1]; got.Name != "auth token" || got.Data != c.data {
			t.Errorf("status %d: %s %q, want auth token %q", c.status, got.Name, got.Data, c.data)
		}
	}
}

package cloud

import (
	"context"
	"net/http"
	"testing"

	"github.com/cedana/cedana/pkg/door/doortest"
)

// A refusal and storage that could not answer are told apart.
func TestCheckConfig(t *testing.T) {
	for _, c := range []struct {
		status int
		data   string
	}{
		{http.StatusOK, "ok"},
		{http.StatusUnauthorized, "refused"},
		{http.StatusBadGateway, "unreachable"},
	} {
		doortest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
		}))
		components := CheckConfig()(context.Background())

		if got := components[len(components)-1]; got.Name != "access" || got.Data != c.data {
			t.Errorf("status %d: %s %q, want access %q", c.status, got.Name, got.Data, c.data)
		}
	}
}

package cmd

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/door"
	"github.com/cedana/cedana/pkg/door/doortest"
)

// Setup waits for a spoke that is not up, or whose cluster is being enrolled. One that says why it
// has no registry to offer (an airgapped cluster, one Cedana Cloud refused) is not waited for.
func TestAskSpoke(t *testing.T) {
	const none = "Cedana Cloud's registry cannot be reached and this was not asked before: the cluster is not enrolled"
	defer func(d string) { config.Global.Door = d }(config.Global.Door)
	for _, c := range []struct {
		name       string
		status     int
		retryAfter string
		body       string
		wait       bool
		reason     string
	}{
		{"a listing", http.StatusOK, "", `{"binaries":[]}`, false, ""},
		{"the spoke is not up", http.StatusBadGateway, "", "", true, "the spoke is not reached"},
		{"any other answer", http.StatusUnauthorized, "", "unauthorized", false, "unauthorized"},
		{"being enrolled", http.StatusServiceUnavailable, "5", "being enrolled", true, "being enrolled"},
		{"not enrolled", http.StatusServiceUnavailable, "", none + "\n", false, none},
	} {
		doortest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if c.retryAfter != "" {
				w.Header().Set("Retry-After", c.retryAfter)
			}
			w.WriteHeader(c.status)
			w.Write([]byte(c.body))
		}))
		if wait, reason := askSpoke(context.Background()); wait != c.wait || reason != c.reason {
			t.Errorf("%s: wait %v, %q; want %v, %q", c.name, wait, reason, c.wait, c.reason)
		}
	}
	config.Global.Door = t.TempDir() + "/none.sock"
	door.Transport.CloseIdleConnections()
	if wait, reason := askSpoke(context.Background()); !wait || reason == "" {
		t.Errorf("a door that does not answer: wait %v, %q", wait, reason)
	}
}

// A node set up while the spoke was away starts over once the spoke lists its registry, not before.
func TestAwaitSpoke(t *testing.T) {
	defer func(d string) { config.Global.Door = d }(config.Global.Door)
	var asked atomic.Int32
	doortest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if asked.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	if !awaitSpoke(t.Context(), time.Millisecond) || asked.Load() != 3 {
		t.Errorf("asked %d times, want 3", asked.Load())
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if awaitSpoke(ended, time.Hour) {
		t.Error("the helper had ended")
	}
}

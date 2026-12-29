// Package doortest serves a door in tests.
package doortest

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/door"
)

// Serve makes handler what is behind the config's door until the test ends.
func Serve(t testing.TB, handler http.Handler) {
	t.Helper()
	before := config.Global.Door
	door.Transport.CloseIdleConnections() // or requests go on to what a door before this one led to
	config.Global.Door = filepath.Join(t.TempDir(), "door.sock")
	listener, err := door.Listen(config.Global.Door)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go server.Serve(listener)
	t.Cleanup(func() {
		server.Close()
		config.Global.Door = before
	})
}

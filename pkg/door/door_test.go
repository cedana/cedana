package door

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/cedana/cedana/pkg/config"
)

func serve(t *testing.T, path, answer string) *http.Server {
	t.Helper()
	listener, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, answer+r.URL.Path) })}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	return server
}

func TestDoor(t *testing.T) {
	defer func(d string) { config.Global.Door = d }(config.Global.Door)
	path := filepath.Join(t.TempDir(), "run", "door.sock")
	config.Global.Door = path
	get := func() (string, error) {
		resp, err := (&http.Client{Transport: Transport}).Get(URL + "/v1/x")
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return string(body), err
	}
	if _, err := get(); err == nil {
		t.Fatal("an answer with nobody at the door")
	}
	if Usable() != (os.Geteuid() == 0) {
		t.Fatal("only root may count on a door that is not there yet")
	}

	first := serve(t, path, "first")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the door is open to others: %v, %v", info.Mode(), err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("left beside the door: %v", entries)
	}
	if got, err := get(); got != "first/v1/x" || err != nil || !Usable() {
		t.Fatalf("got %q, %v", got, err)
	}

	// What it redirects to is reached where it is.
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "elsewhere") }))
	defer elsewhere.Close()
	first.Handler = http.RedirectHandler(elsewhere.URL, http.StatusFound)
	if got, err := get(); got != "elsewhere" || err != nil {
		t.Fatalf("a redirect: %q, %v", got, err)
	}

	// A helper that restarts takes the place of the old one's door, whose closing leaves the new one.
	serve(t, path, "second")
	first.Close()
	if got, err := get(); got != "second/v1/x" || err != nil {
		t.Fatalf("after another took over: %q, %v", got, err)
	}
}

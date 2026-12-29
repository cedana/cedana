package door

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/login"
)

// A machine in no cluster: with a login, what the spoke would pass on comes from Cedana Cloud.
func TestWithoutDoor(t *testing.T) {
	global, dir := config.Global, config.Dir
	t.Cleanup(func() { config.Global, config.Dir = global, dir })
	config.Dir = t.TempDir()

	file := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("the access key was sent on to where a file is")
		}
		io.WriteString(w, "a file")
	}))
	defer file.Close()

	keys := map[string]bool{} // that work
	approved, refused, calls := false, false, 0
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if key != "" && !keys[key] {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"code": 16, "message": "the access key is not valid"}`)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/logins":
			var in struct{ Machine string }
			if _ = json.NewDecoder(r.Body).Decode(&in); in.Machine == "" {
				t.Error("the login names no machine")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "BCDF-GHJK", "secret": "clg_1", "expiresAt": time.Now().Add(10 * time.Minute)})
		case "POST /v1/logins:finish":
			switch {
			case refused:
				io.WriteString(w, `{"state": "refused"}`)
			case !approved:
				approved = true // before the next time it asks
				io.WriteString(w, `{"state": "waiting"}`)
			case !keys["cak_approved"]:
				keys["cak_approved"] = true // but the answer is lost on the way
				w.WriteHeader(http.StatusBadGateway)
			default:
				io.WriteString(w, `{"state": "approved", "key": {"key": {"kind": "machine", "secret": "cak_approved"}, "organization": {"name": "Acme", "capabilities": ["gpu"]}}}`)
			}
		case "GET /v1/access-key":
			io.WriteString(w, `{"key": {"kind": "machine"}, "organization": {"name": "Acme"}}`)
		case "DELETE /v1/access-key":
			delete(keys, key)
			io.WriteString(w, "{}")
		case "GET /v1/registry/binaries/criu/file":
			http.Redirect(w, r, file.URL, http.StatusFound)
		default:
			t.Errorf("Cedana Cloud was asked for %s", r.URL.Path)
		}
	}))
	defer cloud.Close()

	config.Global.Door = filepath.Join(t.TempDir(), "door.sock")
	config.Global.CloudURL = cloud.URL + "/"
	config.Global.AccessKey = ""
	client := &http.Client{Transport: Transport}
	get := func(path string) (string, error) {
		resp, err := client.Get(URL + path)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return string(body), err
	}

	const binary = "/v1/registry/binaries/criu/file?version=v1"
	if _, err := get(binary); !errors.As(err, new(*NoLoginError)) || calls > 0 {
		t.Errorf("without a login: %v, %d calls", err, calls)
	}

	pending, err := login.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for address, want := range map[string]string{
		"acme.cedana.ai": "https://acme.cedana.ai/approve?code=BCDF-GHJK", "http://ui.local:3000/clusters/x": "http://ui.local:3000/approve?code=BCDF-GHJK", "acme": "", "": "",
	} {
		site, err := login.Site(address)
		if (err == nil) != (want != "") || err == nil && pending.URL(site) != want {
			t.Errorf("where to approve a login at %q: %q, %v", address, site, err)
		}
	}
	key, err := pending.Wait(t.Context())
	if err != nil || key.Organization.Name != "Acme" || key.Key.Secret != "cak_approved" {
		t.Fatalf("an approved login: %+v, %v", key, err)
	}
	if err := login.Keep(t.Context(), key.Key.Secret); err != nil {
		t.Fatal(err)
	}
	config.Global.AccessKey = "" // as in a daemon that started before the login
	if body, err := get(binary); err != nil || body != "a file" {
		t.Errorf("with a login: %q, %v", body, err)
	}

	// Another key takes the place of the first, which works no longer
	keys["cak_two"] = true
	if err := login.Keep(t.Context(), "cak_two"); err != nil || keys["cak_approved"] || config.AccessKey() != "cak_two" {
		t.Errorf("another key: %v, those that work %v, kept %q", err, keys, config.AccessKey())
	}
	if Usable() {
		t.Error("a machine with a login waits for a door")
	}
	// Logs and traces are the spoke's, and there is none
	if _, err := get("/otlp/v1/logs"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("logs: %v", err)
	}

	if still, err := login.Logout(t.Context()); still != nil || err != nil || len(keys) != 0 || config.AccessKey() != "" {
		t.Errorf("logged out: %v, %v, those that work %v, kept %q", still, err, keys, config.AccessKey())
	}
	refused = true
	if _, err := pending.Wait(t.Context()); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("a refused login: %v", err)
	}
}

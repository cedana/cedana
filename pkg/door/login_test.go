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
			t.Error("the credential was sent on to where a file is")
		}
		io.WriteString(w, "a file")
	}))
	defer file.Close()

	enrolled := ""                  // the token last enrolled with
	machines := map[string]string{} // the token each id is registered with
	var calls []string
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		var in struct{ EnrollmentToken, ClusterID, Kind string }
		switch r.URL.Path {
		case "/v1/clusters:enroll":
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.ClusterID == "" || in.Kind != "standalone" {
				t.Errorf("enrolled as %+v", in)
			}
			switch {
			case in.EnrollmentToken == "wrong":
				w.WriteHeader(http.StatusUnauthorized)
				io.WriteString(w, `{"code": 16, "message": "the enrollment token is not valid or has expired"}`)
			case machines[in.ClusterID] != "" && machines[in.ClusterID] != in.EnrollmentToken:
				w.WriteHeader(http.StatusForbidden)
				io.WriteString(w, `{"code": 7, "message": "already enrolled with another token"}`)
			default:
				enrolled = in.EnrollmentToken
				machines[in.ClusterID] = enrolled
				_ = json.NewEncoder(w).Encode(map[string]any{"token": "credential of " + enrolled, "expiresAt": time.Now().Add(720 * time.Hour), "capabilities": []string{"gpu"}})
			}
		case "/v1/clusters:deregister":
			_ = json.NewDecoder(r.Body).Decode(&in)
			if machines[in.ClusterID] == in.EnrollmentToken {
				delete(machines, in.ClusterID)
			}
			io.WriteString(w, "{}")
		case "/v1/registry/binaries/criu/file":
			if got := r.Header.Get("Authorization"); got != "Bearer credential of "+enrolled {
				t.Errorf("asked with %q", got)
			}
			http.Redirect(w, r, file.URL, http.StatusFound)
		default:
			t.Errorf("Cedana Cloud was asked for %s", r.URL.Path)
		}
	}))
	defer cloud.Close()

	config.Global.Door = filepath.Join(t.TempDir(), "door.sock")
	config.Global.CloudURL = cloud.URL + "/"
	config.Global.Token = ""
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
	if _, err := get(binary); !errors.As(err, new(*NoLoginError)) || len(calls) > 0 {
		t.Errorf("without a login: %v, %v", err, calls)
	}

	// A token that is refused leaves the machine as it was
	if _, err := login.Login(t.Context(), "wrong"); err == nil || !strings.Contains(err.Error(), "not valid") || config.Global.Token != "" {
		t.Errorf("a wrong token: %v, kept %q", err, config.Global.Token)
	}
	credential, err := login.Login(t.Context(), "one")
	if err != nil || len(credential.Capabilities) != 1 {
		t.Fatalf("login: %v, %v", credential, err)
	}
	config.Global.Token = "" // as in a daemon that started before the login
	for range 2 {
		if body, err := get(binary); err != nil || body != "a file" {
			t.Errorf("with a login: %q, %v", body, err)
		}
	}
	if n := strings.Count(strings.Join(calls, " "), "enroll"); n != 3 { // wrong, one, and one credential for both files
		t.Errorf("enrolled %d times: %v", n, calls)
	}

	// Another token takes the place of the first
	if _, err := login.Login(t.Context(), "two"); err != nil || len(machines) != 1 || enrolled != "two" || config.Global.Token != "two" {
		t.Errorf("another token: %v, registered %v, kept %q", err, machines, config.Global.Token)
	}
	if body, err := get(binary); err != nil || body != "a file" {
		t.Errorf("with the other login: %q, %v", body, err)
	}

	// A machine that lost its config logs in anew
	config.Global.Token = ""
	if _, err := login.Login(t.Context(), "three"); err != nil || config.Global.Token != "three" {
		t.Errorf("without the login it had: %v, kept %q", err, config.Global.Token)
	}

	// Logs and traces are the spoke's, and there is none
	if _, err := get("/otlp/v1/logs"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("logs: %v", err)
	}
	if Usable() {
		t.Error("a machine with a login waits for a door")
	}
}

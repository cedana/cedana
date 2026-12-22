package nodeagent

import (
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cedana/cedana/pkg/config"
)

// The door takes only its own token, and forwards to the spoke as the pod, once the spoke's CA
// is there
func TestDoor(t *testing.T) {
	refuse := false
	spoke := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Cedana-Version", "v1.2.3")
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, strings.Join([]string{r.Method, r.URL.String(), r.Header.Get("Authorization"), string(body)}, " "))
	}))
	defer spoke.Close()

	dir := t.TempDir()
	caPath, tokenPath := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "token")
	if err := os.WriteFile(tokenPath, []byte("pod-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	credential := func() (string, error) {
		token, err := os.ReadFile(tokenPath)
		return string(token), err
	}
	var refused []string
	door := httptest.NewServer(Door(spoke.Listener.Addr().String(), caPath, credential, func(c string) { refused = append(refused, c) }, "door-token"))
	defer door.Close()

	request := func(token string) (int, string, http.Header) {
		req, _ := http.NewRequest(http.MethodPost, door.URL+"/v1/storage/files:upload?a=b", strings.NewReader("body"))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body), resp.Header
	}

	if status, body, _ := request("pod-token"); status != http.StatusUnauthorized {
		t.Errorf("a request without the door's token got %d %q, want 401", status, body)
	}
	if status, body, _ := request("door-token"); status != http.StatusBadGateway {
		t.Errorf("a request before the spoke's CA is there got %d %q, want 502", status, body)
	}

	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: spoke.Certificate().Raw})
	if err := os.WriteFile(caPath, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	status, body, header := request("door-token")
	if want := "POST /v1/storage/files:upload?a=b Bearer pod-token body"; status != http.StatusAccepted || body != want {
		t.Errorf("the spoke got %d %q, want 202 %q", status, body, want)
	}
	if header.Get("X-Cedana-Version") != "v1.2.3" {
		t.Errorf("the spoke's headers were not passed back: %v", header)
	}
	if len(refused) != 0 {
		t.Errorf("a credential the spoke took was refused: %v", refused)
	}

	// The spoke refuses the credential: the door says which.
	if err := os.WriteFile(tokenPath, []byte("old-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	refuse = true
	if status, _, _ := request("door-token"); status != http.StatusUnauthorized || len(refused) != 1 || refused[0] != "old-token" {
		t.Errorf("a refused credential: %d, told %v", status, refused)
	}
}

// The door's token is made once and kept, readable only by root
func TestDoorToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run", "cedana", "door-token")
	first, err := DoorToken(path)
	if err != nil || first == "" {
		t.Fatalf("token %q: %v", first, err)
	}
	again, err := DoorToken(path)
	if err != nil || again != first {
		t.Fatalf("a restarted helper made a new token: %q, %q (%v)", first, again, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("kept as %v (%v)", info.Mode(), err)
	}
}

// The connection root's commands take from the agent's door.env, as the daemon's service does
func TestDoorConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "door.env")
	if c := DoorConnection(path); c != (config.Connection{}) {
		t.Errorf("without the file: %+v", c)
	}
	env := "CEDANA_CONNECTION_URL=http://127.0.0.1:7373\nCEDANA_CONNECTION_AUTH_TOKEN=TOKEN=\n"
	if err := os.WriteFile(path, []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, want := DoorConnection(path), (config.Connection{URL: "http://127.0.0.1:7373", AuthToken: "TOKEN="}); c != want {
		t.Errorf("got %+v, want %+v", c, want)
	}
}

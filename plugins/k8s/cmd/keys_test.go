package cmd

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cedana/cedana/pkg/manifest"
)

// A stand-in for the API server's Secrets of one namespace
type secrets struct {
	t    *testing.T
	data map[string]map[string][]byte
}

func (s *secrets) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const collection = "/api/v1/namespaces/cedana-system/secrets"
	if r.Header.Get("Authorization") != "Bearer token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var body struct {
		Metadata struct{ Name string }
		Data     map[string][]byte
	}
	if r.Body != nil {
		raw, _ := io.ReadAll(r.Body)
		if len(raw) > 0 && json.Unmarshal(raw, &body) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	name := filepath.Base(r.URL.Path)
	switch {
	case r.Method == http.MethodPost && r.URL.Path == collection:
		if _, ok := s.data[body.Metadata.Name]; ok {
			w.WriteHeader(http.StatusConflict)
			return
		}
		s.data[body.Metadata.Name] = body.Data
		w.WriteHeader(http.StatusCreated)
	case filepath.Dir(r.URL.Path) != collection || s.data[name] == nil:
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodGet:
		json.NewEncoder(w).Encode(map[string]any{"data": s.data[name]})
	case r.Method == http.MethodPatch && r.Header.Get("Content-Type") == "application/merge-patch+json":
		for key, value := range body.Data {
			s.data[name][key] = value
		}
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func TestEnsureKeys(t *testing.T) {
	store := &secrets{t: t, data: map[string]map[string][]byte{}}
	server := httptest.NewTLSServer(store)
	defer server.Close()
	api := &kubeAPI{url: server.URL, namespace: "cedana-system", token: "token", client: server.Client()}
	ctx := context.Background()

	added, err := api.ensureKeys(ctx, "keys", []string{"default"})
	if err != nil || !slices.Equal(added, []string{"default"}) {
		t.Fatalf("no secret yet: added %v, err %v", added, err)
	}
	first := store.data["keys"]["default.key"]
	if len(first) == 0 || len(store.data["keys"]["default.pub"]) == 0 {
		t.Fatalf("secret holds %d entries", len(store.data["keys"]))
	}

	// A key that is there stays as it is; one that is not is added beside it
	added, err = api.ensureKeys(ctx, "keys", []string{"default", "next", "next"})
	if err != nil || !slices.Equal(added, []string{"next"}) {
		t.Fatalf("one more key: added %v, err %v", added, err)
	}
	if string(store.data["keys"]["default.key"]) != string(first) || len(store.data["keys"]) != 4 {
		t.Errorf("the key in place was replaced, or the secret holds %d entries", len(store.data["keys"]))
	}
	if added, err = api.ensureKeys(ctx, "keys", []string{"default", "next"}); err != nil || len(added) != 0 {
		t.Errorf("nothing to do: added %v, err %v", added, err)
	}

	delete(store.data["keys"], "next.pub")
	if _, err := api.ensureKeys(ctx, "keys", []string{"next"}); err == nil {
		t.Error("half a key was accepted")
	}
	if _, err := api.ensureKeys(ctx, "keys", []string{"../x"}); err == nil {
		t.Error("a key name that is a path was accepted")
	}
	api.token = "other"
	if _, err := api.ensureKeys(ctx, "keys", []string{"third"}); err == nil {
		t.Error("a refused request was taken as done")
	}

	// What was generated signs and verifies, once it is where a node keeps it
	mounted, host := t.TempDir(), t.TempDir()
	for name, content := range store.data["keys"] {
		os.WriteFile(filepath.Join(mounted, name), content, 0o644) // as a Secret volume has it
	}
	os.WriteFile(filepath.Join(mounted, "next.pub"), []byte("unused"), 0o644)
	signingKey, trustedKeys, err := installKeys(mounted, host, "default", []string{"default"})
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := t.TempDir()
	os.WriteFile(filepath.Join(checkpoint, "img"), []byte("image"), 0o600)
	if err := manifest.Sign(checkpoint, "name", filepath.Join(host, signingKey), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := manifest.Verify(checkpoint, filepath.Join(host, trustedKeys), false); err != nil {
		t.Fatal(err)
	}
}

func TestInstallKeys(t *testing.T) {
	mounted, host := t.TempDir(), t.TempDir()
	for _, name := range []string{"a.key", "a.pub", "b.key", "b.pub", "c.key", "c.pub"} {
		os.WriteFile(filepath.Join(mounted, name), []byte(name), 0o644)
	}
	list := func() []string {
		entries, _ := os.ReadDir(filepath.Join(host, HOST_KEYS_DIR, "trusted"))
		names := []string{}
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return names
	}
	signing := func() string {
		path := filepath.Join(host, HOST_KEYS_DIR, "signing.key")
		data, _ := os.ReadFile(path)
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("signing key: %v, %v", info, err)
		}
		return string(data)
	}

	signingKey, trustedKeys, err := installKeys(mounted, host, "a", []string{"a", "b"})
	if err != nil || signingKey != "/etc/cedana/keys/signing.key" || trustedKeys != "/etc/cedana/keys/trusted" {
		t.Fatalf("%s, %s, %v", signingKey, trustedKeys, err)
	}
	if signing() != "a.key" || !slices.Equal(list(), []string{"a.pub", "b.pub"}) {
		t.Errorf("signs with %s, trusts %v", signing(), list())
	}
	if info, _ := os.Stat(filepath.Join(host, HOST_KEYS_DIR)); info.Mode().Perm() != 0o700 {
		t.Errorf("keys directory is %v", info.Mode())
	}

	// A rotation: what is no longer named is no longer there
	if _, _, err := installKeys(mounted, host, "b", []string{"b", "c"}); err != nil {
		t.Fatal(err)
	}
	if signing() != "b.key" || !slices.Equal(list(), []string{"b.pub", "c.pub"}) {
		t.Errorf("signs with %s, trusts %v", signing(), list())
	}
	if _, err := os.Stat(filepath.Join(host, HOST_KEYS_DIR+".new")); err == nil {
		t.Error("the old keys were left behind")
	}

	// A key the secret does not hold leaves the node as it was
	if _, _, err := installKeys(mounted, host, "b", []string{"b", "d"}); err == nil {
		t.Error("a missing key was accepted")
	}
	if _, _, err := installKeys(mounted, host, "", []string{"b"}); err == nil {
		t.Error("no signing key was accepted")
	}
	if signing() != "b.key" || !slices.Equal(list(), []string{"b.pub", "c.pub"}) {
		t.Errorf("after a failed install: signs with %s, trusts %v", signing(), list())
	}
}

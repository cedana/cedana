package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSignAndVerify(t *testing.T) {
	keys := t.TempDir()
	key := filepath.Join(keys, "node")
	if _, err := GenerateKey(key); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	if _, err := GenerateKey(other); err != nil {
		t.Fatal(err)
	}

	// A checkpoint with a file of several chunks, an empty file, a subdirectory and a symlink
	checkpoint := func() string {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "pages-1.img"), []byte(strings.Repeat("x", 2500)), 0o644)
		os.WriteFile(filepath.Join(dir, "empty.img"), nil, 0o644)
		os.Mkdir(filepath.Join(dir, "sub"), 0o755)
		os.WriteFile(filepath.Join(dir, "sub", "core.img"), []byte("core"), 0o644)
		os.Symlink("../parent", filepath.Join(dir, "parent"))
		if err := Sign(dir, "ckpt", key); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	cases := map[string]struct {
		tamper  func(dir string)
		trusted string
		want    string // "" if it must verify
	}{
		"untouched":         {func(string) {}, key + ".pub", ""},
		"trusted directory": {func(string) {}, keys, ""},
		"restore log added": {func(dir string) { os.WriteFile(filepath.Join(dir, "criu-restore.log"), []byte("log"), 0o644) }, keys, ""},
		"byte flipped": {func(dir string) {
			os.WriteFile(filepath.Join(dir, "pages-1.img"), []byte(strings.Repeat("x", 2499)+"y"), 0o644)
		}, keys, "modified"},
		"file removed":    {func(dir string) { os.Remove(filepath.Join(dir, "empty.img")) }, keys, "missing"},
		"file added":      {func(dir string) { os.WriteFile(filepath.Join(dir, "tty-info.img"), []byte("new"), 0o644) }, keys, "added"},
		"log added below": {func(dir string) { os.WriteFile(filepath.Join(dir, "sub", "x.log"), []byte("new"), 0o644) }, keys, "added"},
		"symlink retargeted": {func(dir string) {
			os.Remove(filepath.Join(dir, "parent"))
			os.Symlink("/etc", filepath.Join(dir, "parent"))
		}, keys, "modified"},
		"file swapped for symlink": {func(dir string) {
			os.Remove(filepath.Join(dir, "sub", "core.img"))
			os.Symlink("/etc/hostname", filepath.Join(dir, "sub", "core.img"))
		}, keys, "is a link"},
		"manifest edited": {func(dir string) {
			data, _ := os.ReadFile(filepath.Join(dir, MANIFEST_FILE))
			os.WriteFile(filepath.Join(dir, MANIFEST_FILE), []byte(strings.Replace(string(data), `"ckpt"`, `"evil"`, 1)), 0o644)
		}, keys, "not valid"},
		"signature removed": {func(dir string) { os.Remove(filepath.Join(dir, SIGNATURE_FILE)) }, keys, "no signature"},
		"untrusted key":     {func(string) {}, other + ".pub", "not trusted"},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := checkpoint()
			c.tamper(dir)
			_, err := Verify(dir, c.trusted)
			if c.want == "" && err != nil {
				t.Fatalf("must verify: %v", err)
			}
			if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("want an error with %q, got: %v", c.want, err)
			}
		})
	}

	t.Run("signing key readable by others", func(t *testing.T) {
		os.Chmod(key, 0o644)
		defer os.Chmod(key, 0o600)
		if err := Sign(t.TempDir(), "ckpt", key); err == nil {
			t.Fatal("must refuse a signing key that others can read")
		}
	})
}

func TestChunks(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f"), []byte("aaaabbbbcc"), 0o644)
	files, err := hashDir(dir, 4)
	if err != nil {
		t.Fatal(err)
	}
	before := files["f"].Chunks
	os.WriteFile(filepath.Join(dir, "f"), []byte("aaaabbbbcd"), 0o644)
	files, _ = hashDir(dir, 4)
	after := files["f"].Chunks
	if len(before) != 3 || before[0] != after[0] || before[1] != after[1] || before[2] == after[2] {
		t.Fatalf("want 3 chunks with only the last one changed: %v %v", before, after)
	}
}

// A link planted where the manifest goes is replaced, not written through.
func TestSignPlantedLink(t *testing.T) {
	key := filepath.Join(t.TempDir(), "node")
	if _, err := GenerateKey(key); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	os.WriteFile(victim, []byte("keep"), 0o644)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "core.img"), []byte("core"), 0o644)
	os.Symlink(victim, filepath.Join(dir, MANIFEST_FILE))
	os.Symlink(victim, filepath.Join(dir, SIGNATURE_FILE))

	if err := Sign(dir, "ckpt", key); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(victim); string(data) != "keep" {
		t.Fatalf("signing wrote through a link: %q", data)
	}
	if _, err := Verify(dir, key+".pub"); err != nil {
		t.Fatal(err)
	}
}

// A link (but CRIU's to the parent checkpoint) could lead a signed name to unsigned content.
func TestSignRefusesLinks(t *testing.T) {
	key := filepath.Join(t.TempDir(), "node")
	if _, err := GenerateKey(key); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "payload.log"), []byte("{}"), 0o644)
	os.Symlink("payload.log", filepath.Join(dir, "process_state.json"))
	if err := Sign(dir, "ckpt", key); err == nil || !strings.Contains(err.Error(), "is a link") {
		t.Fatalf("want an error with \"is a link\", got: %v", err)
	}
}

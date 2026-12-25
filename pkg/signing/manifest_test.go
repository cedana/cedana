package signing

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// signDir signs the checkpoint in dir with the key at path
func signDir(dir, name, path string, hasher Hasher) error {
	key, err := LoadSigningKey(path)
	if err != nil {
		return err
	}
	return key.Sign(dir, name, hasher)
}

func TestSignAndVerify(t *testing.T) {
	keys := t.TempDir()
	key := filepath.Join(keys, "node")
	if _, err := CreateKey(key); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	if _, err := CreateKey(other); err != nil {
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
		if err := signDir(dir, "ckpt", key, nil); err != nil {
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
		}, keys, "modified"}, // a link to a file only root can change is read as that file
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
			_, err := Verify(dir, c.trusted, nil, false)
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
		if err := signDir(t.TempDir(), "ckpt", key, nil); err == nil {
			t.Fatal("must refuse a signing key that others can read")
		}
	})
}

func TestChunks(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f"), []byte("aaaabbbbcc"), 0o644)
	files, err := hashDir(dir, 4, func(string) string { return "" }, false)
	if err != nil {
		t.Fatal(err)
	}
	before := files["f"].Chunks
	os.WriteFile(filepath.Join(dir, "f"), []byte("aaaabbbbcd"), 0o644)
	files, _ = hashDir(dir, 4, func(string) string { return "" }, false)
	after := files["f"].Chunks
	if len(before) != 3 || before[0] != after[0] || before[1] != after[1] || before[2] == after[2] {
		t.Fatalf("want 3 chunks with only the last one changed: %v %v", before, after)
	}
}

// A link planted where the manifest goes is replaced, not written through.
func TestSignPlantedLink(t *testing.T) {
	key := filepath.Join(t.TempDir(), "node")
	if _, err := CreateKey(key); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	os.WriteFile(victim, []byte("keep"), 0o644)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "core.img"), []byte("core"), 0o644)
	os.Symlink(victim, filepath.Join(dir, MANIFEST_FILE))
	os.Symlink(victim, filepath.Join(dir, SIGNATURE_FILE))

	if err := signDir(dir, "ckpt", key, nil); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(victim); string(data) != "keep" {
		t.Fatalf("signing wrote through a link: %q", data)
	}
	if _, err := Verify(dir, key+".pub", nil, false); err != nil {
		t.Fatal(err)
	}
}

// A link (but CRIU's to the parent checkpoint) could lead a signed name to unsigned content.
func TestSignRefusesLinks(t *testing.T) {
	key := filepath.Join(t.TempDir(), "node")
	if _, err := CreateKey(key); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "payload.log"), []byte("{}"), 0o644)
	os.Symlink("payload.log", filepath.Join(dir, "process_state.json"))
	if err := signDir(dir, "ckpt", key, nil); err == nil || !strings.Contains(err.Error(), "is a link") {
		t.Fatalf("want an error with \"is a link\", got: %v", err)
	}
}

// CRIU's log and stats are not signed, and CRIU opens them by name as root: a link left
// under one of those names would have it write wherever the link leads.
func TestUnsignedNamesAreRegularFiles(t *testing.T) {
	key := filepath.Join(t.TempDir(), "node")
	if _, err := CreateKey(key); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	os.WriteFile(victim, []byte("keep"), 0o644)
	for _, name := range []string{"criu-restore.log", "stats-restore", "stats-dump"} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "core.img"), []byte("core"), 0o644)
		os.WriteFile(filepath.Join(dir, "criu-dump.log"), []byte("log"), 0o644)
		os.Symlink(victim, filepath.Join(dir, name))
		if err := signDir(dir, "ckpt", key, nil); err == nil || !strings.Contains(err.Error(), "is not a regular file") {
			t.Fatalf("%s as a link must not be signed, got: %v", name, err)
		}
		// Left after the checkpoint was signed
		os.Remove(filepath.Join(dir, name))
		if err := signDir(dir, "ckpt", key, nil); err != nil {
			t.Fatal(err)
		}
		os.Symlink(victim, filepath.Join(dir, name))
		if _, err := Verify(dir, key+".pub", nil, false); err == nil || !strings.Contains(err.Error(), "is not a regular file") {
			t.Fatalf("%s as a link must not verify, got: %v", name, err)
		}
	}
}

// Storage may keep a checkpoint's large files elsewhere and leave links to them. A restore reads
// through such a link only where no one but root could change the file.
func TestVerifyStorageLinks(t *testing.T) {
	key := filepath.Join(t.TempDir(), "node")
	if _, err := CreateKey(key); err != nil {
		t.Fatal(err)
	}
	dir, backing := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(dir, "pages-1.img"), []byte(strings.Repeat("x", 2500)), 0o600)
	if err := signDir(dir, "ckpt", key, nil); err != nil {
		t.Fatal(err)
	}
	os.Rename(filepath.Join(dir, "pages-1.img"), filepath.Join(backing, "pages-1.img"))
	os.Symlink(filepath.Join(backing, "pages-1.img"), filepath.Join(dir, "pages-1.img"))

	// As root, or as this user for a file of its own
	os.Chmod(backing, 0o755)
	_, err := Verify(dir, key+".pub", nil, false)
	if err != nil {
		t.Fatalf("a link to a file only root can change must verify: %v", err)
	}
	os.WriteFile(filepath.Join(backing, "pages-1.img"), []byte(strings.Repeat("y", 2500)), 0o600)
	if _, err := Verify(dir, key+".pub", nil, false); err == nil || !strings.Contains(err.Error(), "modified") {
		t.Fatalf("changed content behind the link must be refused, got: %v", err)
	}
	os.Chmod(backing, 0o777)
	if _, err := Verify(dir, key+".pub", nil, false); err == nil || !strings.Contains(err.Error(), "not a file only root can change") {
		t.Fatalf("a link into a directory others can write must be refused, got: %v", err)
	}
}

// onTopOf is a plugin that hashes nothing, and made its checkpoint on top of parent
type onTopOf struct {
	Hasher
	parent string
}

func (p onTopOf) Dumped(string) (Dumped, error) { return Dumped{Parent: p.parent}, nil }

func TestVerifyChain(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if _, err := CreateKey(key); err != nil {
		t.Fatal(err)
	}
	// A checkpoint that a plugin reports having made on top of parent
	checkpoint := func(content, parent string, sign bool) string {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "pages-1.img"), []byte(content), 0o600)
		if sign {
			if err := signDir(dir, "ckpt", key, onTopOf{parent: parent}); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	any := func(string) bool { return true }

	base := checkpoint("base", "", true)
	middle := checkpoint("middle", base, true)
	leaf := checkpoint("leaf", middle, true)
	if _, err := VerifyChain(leaf, key+".pub", nil, any); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyChain(leaf, key+".pub", nil, func(dir string) bool { return dir != base }); err == nil || !strings.Contains(err.Error(), "not a directory only root can change") {
		t.Fatalf("a parent that others can change must be refused, got: %v", err)
	}

	os.WriteFile(filepath.Join(base, "pages-1.img"), []byte("BASE"), 0o600)
	if _, err := VerifyChain(leaf, key+".pub", nil, any); err == nil || !strings.Contains(err.Error(), "modified after it was signed") {
		t.Fatalf("a changed parent must be refused, got: %v", err)
	}
	// Signed again by the same key, it is still not the checkpoint that middle was made on
	os.Remove(filepath.Join(base, MANIFEST_FILE))
	os.Remove(filepath.Join(base, SIGNATURE_FILE))
	if err := signDir(base, "ckpt", key, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(base, key+".pub", nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyChain(leaf, key+".pub", nil, any); err == nil || !strings.Contains(err.Error(), "not the one this checkpoint was made on top of") {
		t.Fatalf("another checkpoint in a parent's place must be refused, got: %v", err)
	}

	unsigned := checkpoint("unsigned", "", false)
	onUnsigned := checkpoint("leaf", unsigned, true)
	if _, err := VerifyChain(onUnsigned, key+".pub", nil, any); err == nil || !strings.Contains(err.Error(), "has no signature") {
		t.Fatalf("an unsigned parent must be refused, got: %v", err)
	}

	loop := checkpoint("loop", "", false)
	if err := signDir(loop, "ckpt", key, onTopOf{parent: loop}); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyChain(loop, key+".pub", nil, any); err == nil || !strings.Contains(err.Error(), "does not end") {
		t.Fatalf("a checkpoint that is its own parent must be refused, got: %v", err)
	}
}

// checkpoint.trusted_keys may be a directory of public keys, whatever its name
func TestTrustedKeysDirectory(t *testing.T) {
	keys := filepath.Join(t.TempDir(), "keys[1]")
	os.Mkdir(keys, 0o755)
	key := filepath.Join(keys, "node")
	if _, err := CreateKey(key); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateKey(filepath.Join(keys, "other")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "core.img"), []byte("core"), 0o644)
	if err := signDir(dir, "ckpt", key, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(dir, keys, nil, false); err != nil {
		t.Fatalf("a checkpoint signed by a key in the directory must verify: %v", err)
	}
	if _, err := Verify(dir, t.TempDir(), nil, false); err == nil || !strings.Contains(err.Error(), "no trusted checkpoint keys") {
		t.Fatalf("a directory with no keys must be refused, got: %v", err)
	}
}

// The daemon makes the key pair that checkpoint.signing_key names when there is none, and never
// replaces a key.
func TestCreateKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node")
	var created atomic.Int32
	var nodes sync.WaitGroup
	for range 8 {
		nodes.Go(func() {
			if made, err := CreateKey(path); err != nil {
				t.Error(err)
			} else if made {
				created.Add(1)
			}
		})
	}
	nodes.Wait()
	if created.Load() != 1 {
		t.Fatalf("%d of the nodes made the key", created.Load())
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the private key is not its owner's alone: %v %v", info.Mode(), err)
	}
	key, err := LoadSigningKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if trusted, err := loadTrustedKeys(path + ".pub"); err != nil || trusted[KeyID(key.pk)] == nil {
		t.Fatalf("the public key is not the private one's: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 2 {
		t.Errorf("left more than the pair: %v", entries)
	}

	// A daemon stopped between the two files
	public, _ := os.ReadFile(path + ".pub")
	os.Remove(path + ".pub")
	if made, err := CreateKey(path); made || err != nil {
		t.Errorf("made %v, %v", made, err)
	}
	if now, _ := os.ReadFile(path + ".pub"); string(now) != string(public) {
		t.Errorf("the public key is not back: %q", now)
	}

	os.Remove(path)
	if _, err := CreateKey(path); err == nil || !strings.Contains(err.Error(), "bring it back") {
		t.Errorf("a new key in place of one that is lost: %v", err)
	}
	if now, _ := os.ReadFile(path + ".pub"); string(now) != string(public) {
		t.Error("the public key was replaced")
	}
	os.WriteFile(path, []byte("not a key"), 0o600)
	if _, err := CreateKey(path); err == nil {
		t.Error("an unusable key is no error")
	}
	if data, _ := os.ReadFile(path); string(data) != "not a key" {
		t.Error("an unusable key was replaced")
	}
	if _, err := CreateKey(filepath.Join(t.TempDir(), "unmounted", "node")); err == nil {
		t.Error("a key in a directory that is not there")
	}
}

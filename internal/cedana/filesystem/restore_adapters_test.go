package filesystem

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRootOnly(t *testing.T) {
	// Root owns nothing a test may write as another user, so only the refusals are portable
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "pages-1.img"), []byte("x"), 0o644)
	if os.Getuid() != 0 {
		if rootOnly(dir) {
			t.Fatal("a checkpoint owned by this user counts as root-only")
		}
		return
	}
	os.Chmod(dir, 0o755)
	for parent := filepath.Dir(dir); parent != os.TempDir() && parent != "/"; parent = filepath.Dir(parent) {
		os.Chmod(parent, 0o755)
	}
	if !rootOnly(dir) {
		t.Fatal("a checkpoint only root can write does not count as root-only")
	}
	os.Chmod(filepath.Join(dir, "pages-1.img"), 0o666)
	if rootOnly(dir) {
		t.Fatal("a world-writable file counts as root-only")
	}
	os.Chmod(filepath.Join(dir, "pages-1.img"), 0o644)
	os.Chown(filepath.Join(dir, "pages-1.img"), 1000, 1000)
	if rootOnly(dir) {
		t.Fatal("a file owned by another user counts as root-only")
	}
}

// A checkpoint whose storage keeps its files elsewhere holds links: the private copy a
// verified restore is made from must hold the same links, not fail on them.
func TestPrivateCopyKeepsLinks(t *testing.T) {
	dir := t.TempDir()
	backing := filepath.Join(t.TempDir(), "gpu-mem-0-0")
	if err := os.WriteFile(backing, []byte("memory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "inventory.img"), []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{"gpu-mem-0-0": backing, "parent": "../before"}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}

	private, err := privateCopy(dir)
	defer os.RemoveAll(private)
	if err != nil {
		t.Fatalf("a checkpoint with links was not copied: %v", err)
	}
	for name, target := range links {
		if got, err := os.Readlink(filepath.Join(private, name)); err != nil || got != target {
			t.Errorf("%s: copied as a link to %q (%v), not to %q", name, got, err, target)
		}
	}
	if data, err := os.ReadFile(filepath.Join(private, "gpu-mem-0-0")); err != nil || string(data) != "memory" {
		t.Errorf("the linked file reads %q through the copy: %v", data, err)
	}
	if data, _ := os.ReadFile(filepath.Join(private, "inventory.img")); string(data) != "image" {
		t.Errorf("inventory.img was copied as %q", data)
	}
}

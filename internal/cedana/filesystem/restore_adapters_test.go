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

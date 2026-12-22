package filesystem

import (
	"os"
	"path/filepath"
	"syscall"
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

// A signed dump gives the checkpoint to root, links as links: storage that keeps a
// checkpoint's files elsewhere leaves links, and their targets are that storage's.
func TestMakeRootOnly(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("only root can give files to root")
	}
	dir := t.TempDir()
	os.Chmod(dir, 0o755)
	for parent := filepath.Dir(dir); parent != os.TempDir() && parent != "/"; parent = filepath.Dir(parent) {
		os.Chmod(parent, 0o755)
	}
	backing := filepath.Join(t.TempDir(), "gpu-mem-0-0")
	os.WriteFile(backing, []byte("memory"), 0o666)
	os.Chmod(backing, 0o666)
	os.Chown(backing, 1000, 1000)
	os.Symlink(backing, filepath.Join(dir, "gpu-mem-0-0"))
	os.Mkdir(filepath.Join(dir, "sub"), 0o777)
	for _, name := range []string{"pages-1.img", "sub/gpu-meta"} {
		os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o666)
		os.Chmod(filepath.Join(dir, name), 0o666)
		os.Chown(filepath.Join(dir, name), 1000, 1000)
	}
	os.Chown(dir, 1000, 1000)
	if rootOnly(dir) {
		t.Fatal("a checkpoint of another user counts as root-only")
	}

	if err := makeRootOnly(dir); err != nil {
		t.Fatal(err)
	}
	if !rootOnly(dir) {
		t.Fatal("the checkpoint is not root-only")
	}
	if info, _ := os.Stat(filepath.Join(dir, "pages-1.img")); info.Mode().Perm() != 0o644 {
		t.Errorf("pages-1.img is left %v", info.Mode().Perm())
	}
	info, _ := os.Stat(backing)
	if info.Sys().(*syscall.Stat_t).Uid != 1000 || info.Mode().Perm() != 0o666 {
		t.Error("the target of a link was changed")
	}
}

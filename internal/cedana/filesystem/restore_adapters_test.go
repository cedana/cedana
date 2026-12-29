package filesystem

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/types"
)

func TestRootOnly(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "pages-1.img"), []byte("x"), 0o644)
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
	if os.Getuid() != 0 {
		// Without root, this user's own checkpoint is the one it can trust
		if !rootOnly(dir) {
			t.Fatal("a checkpoint only this user can write does not count")
		}
		return
	}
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

// Whoever has the directory that a checkpoint of root's is in can put theirs in its place after it was seen
// to be root's. It is not restored as root then, and one that is restored is the one that was looked at.
func TestRestoreTakesOnlyRootsAsRoot(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	path := t.TempDir() + "/checkpoint"
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	restore := func() (restored string, err error) {
		handler := RestoreFilesystem(func(_ context.Context, _ types.Opts, _ *daemon.RestoreResp, req *daemon.RestoreReq) (func() <-chan int, error) {
			restored, err = os.Readlink(fmt.Sprintf("/proc/self/fd/%d", req.GetCriu().GetImagesDirFd()))
			return nil, err
		})
		_, err = handler(t.Context(), types.Opts{Storage: &Storage{}}, &daemon.RestoreResp{}, &daemon.RestoreReq{Type: "process", Path: path})
		return restored, err
	}
	if restored, err := restore(); err != nil || restored != path {
		t.Fatalf("restored %q: %v", restored, err)
	}
	if err := os.Chown(path, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	if _, err := restore(); err == nil {
		t.Error("a user's checkpoint was restored as root")
	}
}

// named finds what it stores by name, as CSX does, and gives a path of its own for it
type named struct {
	Storage
	dir string
}

func (n named) ReadPath(_ context.Context, path string) (string, func() error, error) {
	return filepath.Join(n.dir, filepath.Base(path)), nil, nil
}

func (n named) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	return n.Storage.Open(ctx, filepath.Join(n.dir, filepath.Base(path)))
}

func TestRestoreFromAStorageThatGoesByName(t *testing.T) {
	images, storage := t.TempDir(), named{dir: t.TempDir()}
	if err := os.WriteFile(filepath.Join(images, "inventory.img"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(filepath.Join(storage.dir, "dump.tar"))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(cedana_io.Tar(images, file, "tar", false), file.Close()); err != nil {
		t.Fatal(err)
	}
	restore := RestoreFilesystem(func(_ context.Context, opts types.Opts, _ *daemon.RestoreResp, _ *daemon.RestoreReq) (func() <-chan int, error) {
		_, err := opts.DumpFs.Stat("inventory.img")
		return nil, err
	})
	if _, err := restore(t.Context(), types.Opts{Storage: &storage}, &daemon.RestoreResp{}, &daemon.RestoreReq{Type: "process", Path: "named://dump.tar"}); err != nil {
		t.Fatal(err)
	}
}

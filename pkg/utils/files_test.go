package utils

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A file written right before the timeout fires, e.g. a pid file written by a runtime that
// then exits (crun --detach), is still returned rather than timing out
func TestWaitForFileWrittenBeforeTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pid")
	os.WriteFile(path, []byte("1234"), 0o644)

	timeout := make(chan struct{})
	close(timeout) // already fired, before the first tick

	data, err := WaitForFile(context.Background(), path, timeout)
	if err != nil {
		t.Fatalf("got error %v, want the file", err)
	}
	if string(data) != "1234" {
		t.Errorf("got %q, want %q", data, "1234")
	}
}

func TestWaitForFileTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing")

	timeout := make(chan struct{})
	close(timeout)

	if _, err := WaitForFile(context.Background(), path, timeout); err == nil {
		t.Error("got no error for a file that never appeared")
	}
}

// T14: ChownTreeNoFollow changes the owner of each entry of a tree and of a symbolic link,
// does not change the target of the link, and fails when a directory becomes a symbolic
// link after the read of its parent.
func TestChownTreeNoFollow(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to change owners")
	}
	const uid, gid = 1001, 1001
	base, err := os.MkdirTemp("/var/tmp", "chown-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	tree := filepath.Join(base, "images")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(tree, "sub", "deeper"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(tree, "pages-1.img"), filepath.Join(tree, "sub", "deeper", "x"), filepath.Join(outside, "shadow")} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(outside, "shadow"), filepath.Join(tree, "link-to-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(tree, "link-to-dir")); err != nil {
		t.Fatal(err)
	}
	if err := ChownTreeNoFollow(tree, uid, gid); err != nil {
		t.Fatal(err)
	}
	owner := func(p string) uint32 {
		var st syscall.Stat_t
		if err := syscall.Lstat(p, &st); err != nil {
			t.Fatal(err)
		}
		return st.Uid
	}
	for _, p := range []string{tree, filepath.Join(tree, "pages-1.img"), filepath.Join(tree, "sub", "deeper", "x"),
		filepath.Join(tree, "link-to-file"), filepath.Join(tree, "link-to-dir")} {
		if owner(p) != uid {
			t.Errorf("%s has owner %d, want %d", p, owner(p), uid)
		}
	}
	for _, p := range []string{outside, filepath.Join(outside, "shadow")} {
		if owner(p) != 0 {
			t.Errorf("the walk changed %s, which is outside the tree", p)
		}
	}

	// A directory that becomes a symbolic link after the read of its parent.
	orig := beforeOpenSubdir
	defer func() { beforeOpenSubdir = orig }()
	beforeOpenSubdir = func(p string) {
		if filepath.Base(p) == "sub" {
			_ = os.Rename(p, p+".moved")
			_ = os.Symlink(outside, p)
		}
	}
	if err := ChownTreeNoFollow(tree, uid+1, gid+1); err == nil {
		t.Fatal("a directory replaced by a symbolic link during the walk must fail the walk")
	}
	if owner(filepath.Join(outside, "shadow")) != 0 {
		t.Fatal("the walk followed the symbolic link out of the tree")
	}
}

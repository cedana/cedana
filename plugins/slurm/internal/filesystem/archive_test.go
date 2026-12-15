//go:build linux

package filesystem

import (
	"archive/tar"
	"bytes"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"
	"golang.org/x/sys/unix"
)

const noLimit = math.MaxUint64

func TestArchiveExtractDir(t *testing.T) {
	// For the modes to be what they're created with
	defer syscall.Umask(syscall.Umask(0))

	src := t.TempDir()
	mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(src, "a/b"), 0o750))
	must(os.WriteFile(filepath.Join(src, "a/b/data"), []byte("hello"), 0o640))
	must(os.WriteFile(filepath.Join(src, "empty"), nil, 0o600))
	must(os.WriteFile(filepath.Join(src, "sticky"), []byte("x"), 0o644))
	must(os.Chmod(filepath.Join(src, "sticky"), 0o644|os.ModeSetgid))
	must(os.Symlink("a/b/data", filepath.Join(src, "link")))
	must(os.Symlink("/etc/passwd", filepath.Join(src, "abs")))
	must(os.Link(filepath.Join(src, "a/b/data"), filepath.Join(src, "hardlink")))
	must(unix.Mkfifo(filepath.Join(src, "fifo"), 0o620))
	// An xattr, and a capability if we may set one. Neither survives a chown of the file.
	if err := unix.Setxattr(filepath.Join(src, "sticky"), "user.test", []byte("value"), 0); err != nil && !errors.Is(err, unix.ENOTSUP) {
		t.Fatal(err)
	}
	capability := []byte{1, 0, 0, 2, 0, 4, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0} // NET_BIND_SERVICE, effective
	if err := unix.Setxattr(filepath.Join(src, "a/b/data"), "security.capability", capability, 0); err != nil && !errors.Is(err, unix.EPERM) {
		t.Fatal(err)
	}
	must(os.Chtimes(filepath.Join(src, "a/b/data"), mtime, mtime))
	must(os.Chtimes(filepath.Join(src, "a"), mtime, mtime))
	must(os.Chmod(src, 0o770|os.ModeSetgid|os.ModeSticky))
	must(os.Chtimes(src, mtime, mtime))
	// Nothing can be created in it once it has this mode
	must(os.Chmod(filepath.Join(src, "a/b"), 0o500))
	t.Cleanup(func() { os.Chmod(filepath.Join(src, "a/b"), 0o750) })

	var buf bytes.Buffer
	written, err := archiveDir(src, &buf, noLimit, nil)
	must(err)
	if written != 6 { // "hello" once, and "x"
		t.Errorf("expected 6 bytes of contents, got %d", written)
	}
	if size, err := contentSize(src, nil); err != nil || size != written {
		t.Errorf("expected a size of %d, got %d, %v", written, size, err)
	}

	dst := t.TempDir()
	t.Cleanup(func() { os.Chmod(filepath.Join(dst, "a/b"), 0o750) })
	must(os.WriteFile(filepath.Join(dst, "empty"), []byte("stale"), 0o666)) // to be replaced
	must(extractDir(bytes.NewReader(buf.Bytes()), dst))

	data, err := os.ReadFile(filepath.Join(dst, "a/b/data"))
	must(err)
	if string(data) != "hello" {
		t.Errorf("unexpected contents %q", data)
	}

	for path, mode := range map[string]os.FileMode{
		".":        os.ModeDir | 0o770 | os.ModeSetgid | os.ModeSticky,
		"a":        os.ModeDir | 0o750,
		"a/b":      os.ModeDir | 0o500,
		"a/b/data": 0o640,
		"empty":    0o600,
		"sticky":   0o644 | os.ModeSetgid,
		"fifo":     os.ModeNamedPipe | 0o620,
	} {
		info, err := os.Lstat(filepath.Join(dst, path))
		must(err)
		if info.Mode() != mode {
			t.Errorf("%s: expected mode %v, got %v", path, mode, info.Mode())
		}
	}

	if info, _ := os.Stat(filepath.Join(dst, "empty")); info.Size() != 0 {
		t.Errorf("stale file was not replaced")
	}

	for _, path := range []string{".", "a", "a/b/data"} {
		info, err := os.Stat(filepath.Join(dst, path))
		must(err)
		if !info.ModTime().Equal(mtime) {
			t.Errorf("%s: expected mtime %v, got %v", path, mtime, info.ModTime())
		}
	}

	for path, attr := range map[string]string{"sticky": "user.test", "a/b/data": "security.capability"} {
		want := make([]byte, 64)
		n, err := unix.Getxattr(filepath.Join(src, path), attr, want)
		if err != nil {
			continue // couldn't be set here
		}
		got := make([]byte, 64)
		m, err := unix.Getxattr(filepath.Join(dst, path), attr, got)
		if err != nil {
			t.Errorf("%s: expected xattr %s, got %v", path, attr, err)
		} else if !bytes.Equal(want[:n], got[:m]) {
			t.Errorf("%s: expected xattr %s %q, got %q", path, attr, want[:n], got[:m])
		}
	}

	for link, target := range map[string]string{"link": "a/b/data", "abs": "/etc/passwd"} {
		got, err := os.Readlink(filepath.Join(dst, link))
		must(err)
		if got != target {
			t.Errorf("%s: expected target %q, got %q", link, target, got)
		}
	}

	// Still the one file, by either name
	must(os.WriteFile(filepath.Join(dst, "hardlink"), []byte("changed"), 0o640))
	data, err = os.ReadFile(filepath.Join(dst, "a/b/data"))
	must(err)
	if string(data) != "changed" {
		t.Errorf("hardlink is a file of its own, other name still has %q", data)
	}
}

func TestArchiveDirLimit(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "small"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Takes up nothing, but would be written in full
	sparse, err := os.Create(filepath.Join(src, "sparse"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sparse.Truncate(1 << 40); err != nil {
		t.Skipf("no sparse files here: %v", err)
	}
	sparse.Close()

	size, err := contentSize(src, nil)
	if err != nil || size != 1<<40+5 {
		t.Errorf("expected a size of %d, got %d, %v", 1<<40+5, size, err)
	}

	var buf bytes.Buffer
	written, err := archiveDir(src, &buf, 1<<20, nil)
	if err == nil {
		t.Error("expected an error")
	}
	if written > 5 || buf.Len() > 1<<20 {
		t.Errorf("wrote %d bytes of contents, %d in all", written, buf.Len())
	}

	if _, err := archiveDir(src, &bytes.Buffer{}, 4, nil); err == nil {
		t.Error("expected an error with a limit below the smallest file")
	}
}

// Needs a mount to cross, so only runs for root
func TestExtractDirStaysOnFilesystem(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to mount")
	}

	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "cache/data"), []byte("from the dump"), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := archiveDir(src, &buf, noLimit, nil); err != nil {
		t.Fatal(err)
	}

	dst := t.TempDir()
	mounted := filepath.Join(dst, "cache")
	if err := os.Mkdir(mounted, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mount("tmpfs", mounted, "tmpfs", 0, ""); err != nil {
		t.Skipf("not allowed to mount: %v", err)
	}
	defer syscall.Unmount(mounted, syscall.MNT_DETACH)

	before, err := os.Stat(mounted)
	if err != nil {
		t.Fatal(err)
	}

	if err := extractDir(bytes.NewReader(buf.Bytes()), dst); err == nil {
		t.Error("expected an error")
	}
	if entries, _ := os.ReadDir(mounted); len(entries) != 0 {
		t.Errorf("wrote into the other filesystem: %v", entries)
	}
	if after, _ := os.Stat(mounted); after.Mode() != before.Mode() {
		t.Errorf("changed the mode of the other filesystem from %v to %v", before.Mode(), after.Mode())
	}
}

func TestExtractDirStaysInside(t *testing.T) {
	outside := t.TempDir()

	archive := func(entries ...tar.Header) *bytes.Reader {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, header := range entries {
			header.Size = 0
			if err := tw.WriteHeader(&header); err != nil {
				t.Fatal(err)
			}
		}
		tw.Close()
		return bytes.NewReader(buf.Bytes())
	}

	t.Run("DotDot", func(t *testing.T) {
		err := extractDir(archive(tar.Header{Name: "../escaped", Typeflag: tar.TypeReg, Mode: 0o644}), t.TempDir())
		if err == nil {
			t.Error("expected an error")
		}
	})

	t.Run("Absolute", func(t *testing.T) {
		err := extractDir(archive(tar.Header{Name: filepath.Join(outside, "escaped"), Typeflag: tar.TypeReg, Mode: 0o644}), t.TempDir())
		if err == nil {
			t.Error("expected an error")
		}
	})

	t.Run("LinkToOutside", func(t *testing.T) {
		err := extractDir(archive(
			tar.Header{Name: "in", Typeflag: tar.TypeLink, Linkname: "../" + filepath.Base(outside) + "/escaped"},
		), t.TempDir())
		if err == nil {
			t.Error("expected an error")
		}
	})

	t.Run("RootNotADirectory", func(t *testing.T) {
		err := extractDir(archive(tar.Header{Name: ".", Typeflag: tar.TypeReg, Mode: 0o644}), t.TempDir())
		if err == nil {
			t.Error("expected an error")
		}
	})

	t.Run("ThroughExistingSymlink", func(t *testing.T) {
		dst := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(dst, "out")); err != nil {
			t.Fatal(err)
		}
		err := extractDir(archive(
			tar.Header{Name: "out", Typeflag: tar.TypeDir, Mode: 0o777, Uid: os.Getuid(), Gid: os.Getgid()},
			tar.Header{Name: "out/escaped", Typeflag: tar.TypeReg, Mode: 0o644, Uid: os.Getuid(), Gid: os.Getgid()},
		), dst)
		if err == nil {
			t.Error("expected an error")
		}
	})

	t.Run("ThroughSymlink", func(t *testing.T) {
		err := extractDir(archive(
			tar.Header{Name: "out", Typeflag: tar.TypeSymlink, Linkname: outside, Uid: os.Getuid(), Gid: os.Getgid()},
			tar.Header{Name: "out/escaped", Typeflag: tar.TypeReg, Mode: 0o644, Uid: os.Getuid(), Gid: os.Getgid()},
		), t.TempDir())
		if err == nil {
			t.Error("expected an error")
		}
	})

	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("wrote outside of the directory: %v", entries)
	}
}

func TestSaveLoadPrivateMounts(t *testing.T) {
	fs := afero.NewMemMapFs()

	got, err := loadPrivateMounts(fs)
	if err != nil || got != nil {
		t.Fatalf("expected nothing from an empty dump, got %v, %v", got, err)
	}

	expected := []privateMount{{Mountpoint: "/tmp", FSType: "ext4", Archive: "private_mount-0.tar"}}
	if err := savePrivateMounts(fs, expected); err != nil {
		t.Fatal(err)
	}
	got, err = loadPrivateMounts(fs)
	if err != nil || len(got) != 1 || got[0] != expected[0] {
		t.Fatalf("expected %v, got %v, %v", expected, got, err)
	}

	// Not being able to tell is not the same as there being none
	if _, err := loadPrivateMounts(failingFs{fs}); err == nil {
		t.Error("expected an error")
	}

	for _, bad := range []string{
		`[{"mountpoint":"/var/tmp","fstype":"tmpfs","archive":"../../etc/shadow"}]`,
		`[{"mountpoint":"/var/tmp","fstype":"tmpfs","archive":""}]`,
		`[{"mountpoint":"var/tmp","fstype":"tmpfs","archive":"a.tar"}]`,
	} {
		fs := afero.NewMemMapFs()
		afero.WriteFile(fs, PRIVATE_MOUNTS_FILE, []byte(bad), 0o644)
		if _, err := loadPrivateMounts(fs); err == nil {
			t.Errorf("expected an error for %s", bad)
		}
	}
}

type failingFs struct{ afero.Fs }

func (failingFs) Open(string) (afero.File, error) { return nil, errors.New("connection reset") }

func TestExtractLeavesWhatItMayNotSet(t *testing.T) {
	// The root of the filesystem is nobody's to chown or chmod but root's, as the root of a
	// job's mount is the launcher's. Everything is a no-op or left alone, never an error.
	root, err := os.OpenRoot("/")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	info, err := root.Lstat(".")
	if err != nil {
		t.Fatal(err)
	}
	st := info.Sys().(*syscall.Stat_t)
	if err := setOwner(root, ".", int(st.Uid), int(st.Gid)); err != nil {
		t.Errorf("the owner it has already: %v", err)
	}
	if err := setMode(root, ".", info.Mode()); err != nil {
		t.Errorf("the mode it has already: %v", err)
	}
	if os.Getuid() != 0 {
		if err := setOwner(root, ".", os.Getuid(), os.Getgid()); err != nil {
			t.Errorf("an owner we may not set: %v", err)
		}
		if err := setMode(root, ".", info.Mode()^0o001); err != nil {
			t.Errorf("a mode we may not set: %v", err)
		}
		if err := setTimes(root, ".", time.Unix(0, 0), time.Unix(0, 0)); err != nil {
			t.Errorf("times we may not set: %v", err)
		}

		// Anything inside the mount has to be as it was, though
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		inside, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer inside.Close()
		if err := setOwner(inside, "file", 0, 0); err == nil {
			t.Error("expected giving a file to root to fail")
		}
	}
}

// The controller's segment, booking file and .misc directory are left out. The rest stays.
func TestArchiveDirSkipsGPUController(t *testing.T) {
	src := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(src, "cedana-gpu.1234"), make([]byte, 1<<16), 0o666))
	must(os.WriteFile(filepath.Join(src, "cedana-gpu.1234.booking"), nil, 0o600))
	must(os.MkdirAll(filepath.Join(src, "cedana-gpu.1234.misc"), 0o777))
	must(os.WriteFile(filepath.Join(src, "cedana-gpu.1234.misc/hostmem-1"), []byte("x"), 0o600))
	must(os.WriteFile(filepath.Join(src, "sglang_loads_abc.shm"), []byte("load"), 0o600))
	must(os.MkdirAll(filepath.Join(src, "job/cedana-gpu.keep"), 0o700))
	must(os.WriteFile(filepath.Join(src, "job/cedana-gpu.keep/data"), []byte("mine"), 0o600))
	// The controller's log directory
	must(os.MkdirAll(filepath.Join(src, "cedana-gpu.5678"), 0o755))
	must(os.WriteFile(filepath.Join(src, "cedana-gpu.5678/cedana-gpu-controller-1.log"), []byte("log"), 0o644))
	must(os.Symlink("/usr/local/lib/libcedana-gpu.so", filepath.Join(src, "cedana-gpu.5678/libcuda.so.1")))

	size, err := contentSize(src, isGPUControllerShm)
	if err != nil {
		t.Fatal(err)
	}
	if size != 11 { // "load", "mine" and "log"
		t.Errorf("contentSize counted the controller's shared memory: %d", size)
	}

	var buf bytes.Buffer
	written, err := archiveDir(src, &buf, noLimit, isGPUControllerShm)
	if err != nil {
		t.Fatal(err)
	}
	if written != size {
		t.Errorf("archived %d bytes, contentSize said %d", written, size)
	}

	names := map[string]bool{}
	tr := tar.NewReader(&buf)
	for {
		header, err := tr.Next()
		if err != nil {
			break
		}
		names[header.Name] = true
	}
	for _, kept := range []string{".", "sglang_loads_abc.shm", "job", "job/cedana-gpu.keep", "job/cedana-gpu.keep/data",
		"cedana-gpu.5678", "cedana-gpu.5678/cedana-gpu-controller-1.log", "cedana-gpu.5678/libcuda.so.1"} {
		if !names[kept] {
			t.Errorf("%s was not archived", kept)
		}
	}
	for _, skipped := range []string{"cedana-gpu.1234", "cedana-gpu.1234.booking", "cedana-gpu.1234.misc", "cedana-gpu.1234.misc/hostmem-1"} {
		if names[skipped] {
			t.Errorf("%s was archived", skipped)
		}
	}
}

// A name skipped at open (replaced by someone else after the walk saw it) is not linked to: the
// file's next name is archived with its contents
func TestArchiveDirHardlinkToSkippedName(t *testing.T) {
	src := t.TempDir()
	a, b, c := filepath.Join(src, "a"), filepath.Join(src, "b"), filepath.Join(src, "c")
	if err := os.WriteFile(a, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Three names, so the file still has more than one when the walk reaches b
	if err := os.Link(a, b); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(a, c); err != nil {
		t.Fatal(err)
	}
	// Runs between the walk's stat of a and its open
	replaceA := func(rel string, _ fs.FileInfo) bool {
		if rel == "a" {
			other := filepath.Join(t.TempDir(), "other")
			if err := os.WriteFile(other, []byte("other"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(other, a); err != nil {
				t.Fatal(err)
			}
		}
		return false
	}

	var buf bytes.Buffer
	if _, err := archiveDir(src, &buf, noLimit, replaceA); err != nil {
		t.Fatal(err)
	}
	entries := map[string]*tar.Header{}
	tr := tar.NewReader(bytes.NewReader(buf.Bytes()))
	for {
		header, err := tr.Next()
		if err != nil {
			break
		}
		entries[header.Name] = header
	}
	if entries["a"] != nil {
		t.Error("a, replaced before it was opened, was archived")
	}
	if h := entries["b"]; h == nil || h.Typeflag != tar.TypeReg || h.Size != 4 {
		t.Errorf("b: %+v, want a regular file with the contents", h)
	}
	if h := entries["c"]; h == nil || h.Typeflag != tar.TypeLink || h.Linkname != "b" {
		t.Errorf("c: %+v, want a link to b", h)
	}

	dst := t.TempDir()
	if err := extractDir(bytes.NewReader(buf.Bytes()), dst); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"b", "c"} {
		if data, err := os.ReadFile(filepath.Join(dst, name)); err != nil || string(data) != "data" {
			t.Errorf("restored %s: %q, %v", name, data, err)
		}
	}
}

func TestNotArchivedEngineTmp(t *testing.T) {
	src := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(rel, content string) {
		t.Helper()
		must(os.MkdirAll(filepath.Join(src, filepath.Dir(rel)), 0o755))
		must(os.WriteFile(filepath.Join(src, rel), []byte(content), 0o600))
	}
	write("marker", "job")
	// The engine's working directory, at the top as with TMPDIR unset, with a staged checkpoint
	write(".cedana-123/checkpoint/pages-1.img", string(make([]byte, 1<<16)))
	// One deeper, as with a dump started by hand with TMPDIR=/tmp/work
	write("work/.cedana-abc/checkpoint/pages-1.img", string(make([]byte, 1<<16)))
	// Left by a dump that was killed
	write(".cedana-old/checkpoint/pages-1.img", string(make([]byte, 1<<16)))
	// The job's own, named like them but not one: a file at the top, a directory deeper down
	write(".cedana-notes", "mine")
	write("job/.cedana-789/data", "ours")

	archived := func(skip skipFunc) (map[string]bool, uint64) {
		t.Helper()
		size, err := contentSize(src, skip)
		must(err)
		var buf bytes.Buffer
		written, err := archiveDir(src, &buf, noLimit, skip)
		must(err)
		if written != size {
			t.Errorf("archived %d bytes, contentSize said %d", written, size)
		}
		names := map[string]bool{}
		tr := tar.NewReader(&buf)
		for {
			header, err := tr.Next()
			if err != nil {
				break
			}
			names[header.Name] = true
		}
		return names, size
	}
	stat := func(path string) os.FileInfo {
		t.Helper()
		info, err := os.Stat(path)
		must(err)
		return info
	}
	expect := func(name string, names map[string]bool, kept, skipped []string) {
		t.Helper()
		for _, k := range kept {
			if !names[k] {
				t.Errorf("engine's TMPDIR %s: %s was not archived", name, k)
			}
		}
		for _, s := range skipped {
			if names[s] {
				t.Errorf("engine's TMPDIR %s: %s was archived", name, s)
			}
		}
	}
	jobs := []string{".", "marker", ".cedana-notes", "job/.cedana-789/data"}
	top := []string{".cedana-123", ".cedana-123/checkpoint/pages-1.img", ".cedana-old", ".cedana-old/checkpoint/pages-1.img"}
	deeper := []string{"work/.cedana-abc", "work/.cedana-abc/checkpoint/pages-1.img"}

	// At the top of the mount: by identity, and the killed dump's by name. Nothing else, and the
	// size counts only what's archived: "job", "mine", "ours", and the other dump's deeper down
	names, size := archived(notArchived(stat(filepath.Join(src, ".cedana-123"))))
	if size != 11+1<<16 {
		t.Errorf("contentSize counted the engine's working directories: %d", size)
	}
	expect("at the top", names, append(jobs, deeper...), top)

	// Deeper down: by identity only
	names, _ = archived(notArchived(stat(filepath.Join(src, "work/.cedana-abc"))))
	expect("deeper", names, jobs, append(top, deeper...))

	// The mount itself (TMPDIR unset), elsewhere, or missing: only what's at the top by name
	for name, engineTmp := range map[string]os.FileInfo{"the mount": stat(src), "elsewhere": stat(t.TempDir()), "missing": nil} {
		names, _ := archived(notArchived(engineTmp))
		expect(name, names, append(jobs, deeper...), top)
	}
}

func TestOpenSame(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := info.Sys().(*syscall.Stat_t)

	f, err := openSame(path, st)
	if err != nil || f == nil {
		t.Fatalf("openSame of the same file: %v, %v", f, err)
	}
	f.Close()
	if err := os.Link(path, path+".kept"); err != nil { // the inode stays in use
		t.Fatal(err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", path); err != nil {
		t.Fatal(err)
	}
	if f, err := openSame(path, st); err != nil || f != nil {
		t.Errorf("openSame followed a symlink put in place: %v, %v", f, err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	if f, err := openSame(path, st); err != nil || f != nil {
		t.Errorf("openSame opened another file by the same name: %v, %v", f, err)
	}
}

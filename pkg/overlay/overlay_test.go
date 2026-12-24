package overlay

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	runc_proto "buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/runc"
	"github.com/spf13/afero"
	"golang.org/x/sys/unix"
)

func TestDumpAndRestoreUpperDirRoundTrip(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	dst := t.TempDir()
	dumpFs := afero.NewMemMapFs()

	// Create nested directory, regular file with exact 0664 mode (even under umask 0022),
	// symlink, FIFO, and skipped mount directory.
	if err := os.MkdirAll(filepath.Join(src, "opt", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	fPath := filepath.Join(src, "opt", "app", "state.dat")
	payload := []byte("checkpointed-overlay-payload-1234567890")
	if err := os.WriteFile(fPath, payload, 0o664); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(fPath, 0o664); err != nil {
		t.Fatal(err)
	}
	fixedMtime := time.Unix(1700000000, 0)
	if err := os.Chtimes(fPath, fixedMtime, fixedMtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("state.dat", filepath.Join(src, "opt", "app", "latest.lnk")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(src, "opt", "app", "pipe.fifo"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "tmp", "skip.txt"), []byte("should-not-copy"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Hard link to verify UpperDirContentSize counts inode once.
	if err := os.Link(fPath, filepath.Join(src, "opt", "app", "state.hardlink")); err != nil {
		t.Fatal(err)
	}
	sz, err := UpperDirContentSize(src, []string{"/tmp"})
	if err != nil {
		t.Fatalf("UpperDirContentSize: %v", err)
	}
	if sz != uint64(len(payload)) {
		t.Fatalf("UpperDirContentSize=%d want %d", sz, len(payload))
	}

	written, err := DumpUpperDir(ctx, dumpFs, src, DumpOpts{
		SkipMounts: []string{"/tmp"},
		BatchSize:  2, // force multiple batch files
		ChunkSize:  8, // force multi-chunk streaming
	})
	if err != nil {
		t.Fatalf("DumpUpperDir: %v", err)
	}
	if written != uint64(len(payload)) {
		t.Fatalf("written=%d want %d (shared hardlink inode counted once)", written, len(payload))
	}

	// Restore under strict umask 0022 to verify explicit post-create chmod preserves 0664.
	oldMask := syscall.Umask(0o022)
	defer syscall.Umask(oldMask)

	restored, err := RestoreToUpperDirWithOpts(ctx, dumpFs, dst, RestoreOpts{FuseWhiteoutFallback: true})
	if err != nil {
		t.Fatalf("RestoreToUpperDirWithOpts: %v", err)
	}
	if !restored {
		t.Fatal("expected restored == true")
	}

	gotBytes, err := os.ReadFile(filepath.Join(dst, "opt", "app", "state.dat"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBytes) != string(payload) {
		t.Fatalf("content=%q want %q", gotBytes, payload)
	}
	info, err := os.Lstat(filepath.Join(dst, "opt", "app", "state.dat"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o664 {
		t.Fatalf("mode=%#o want 0664", info.Mode().Perm())
	}
	if !info.ModTime().Equal(fixedMtime) {
		t.Fatalf("mtime=%v want %v", info.ModTime(), fixedMtime)
	}

	// Verify restored hardlink shares the exact same inode and updates together.
	restoredPrimary := filepath.Join(dst, "opt", "app", "state.dat")
	restoredHardlink := filepath.Join(dst, "opt", "app", "state.hardlink")
	var st1, st2 syscall.Stat_t
	if err := syscall.Lstat(restoredPrimary, &st1); err != nil {
		t.Fatalf("stat primary: %v", err)
	}
	if err := syscall.Lstat(restoredHardlink, &st2); err != nil {
		t.Fatalf("stat hardlink: %v", err)
	}
	if st1.Dev != st2.Dev || st1.Ino != st2.Ino || st1.Nlink < 2 {
		t.Fatalf("expected shared hardlink inode: st1=(dev=%d,ino=%d,nlink=%d) st2=(dev=%d,ino=%d,nlink=%d)",
			st1.Dev, st1.Ino, st1.Nlink, st2.Dev, st2.Ino, st2.Nlink)
	}
	if err := os.WriteFile(restoredPrimary, []byte("mutated-via-primary"), 0o664); err != nil {
		t.Fatal(err)
	}
	hlBytes, err := os.ReadFile(restoredHardlink)
	if err != nil || string(hlBytes) != "mutated-via-primary" {
		t.Fatalf("writing primary did not update restored hardlink: got=%q err=%v", hlBytes, err)
	}

	lnkTarget, err := os.Readlink(filepath.Join(dst, "opt", "app", "latest.lnk"))
	if err != nil || lnkTarget != "state.dat" {
		t.Fatalf("symlink=%q err=%v", lnkTarget, err)
	}
	fifoInfo, err := os.Lstat(filepath.Join(dst, "opt", "app", "pipe.fifo"))
	if err != nil || fifoInfo.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("fifo stat=%v err=%v", fifoInfo, err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "tmp", "skip.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected skipped /tmp file not restored, err=%v", err)
	}
}

func TestDumpUpperDirMaxBytesAndEmpty(t *testing.T) {
	ctx := context.Background()
	emptyDir := t.TempDir()
	dumpFs := afero.NewMemMapFs()

	written, err := DumpUpperDir(ctx, dumpFs, emptyDir, DumpOpts{MaxBytes: 100})
	if err != nil || written != 0 {
		t.Fatalf("empty dump: written=%d err=%v", written, err)
	}
	raw, err := afero.ReadFile(dumpFs, DumpRWLayerManifestKey)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]int
	if err := json.Unmarshal(raw, &m); err != nil || m["total_batches"] != 0 {
		t.Fatalf("empty manifest=%s err=%v", raw, err)
	}

	// Exceeding MaxBytes fails with ErrOverlayTooLarge.
	bigDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(bigDir, "big.bin"), make([]byte, 200), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = DumpUpperDir(ctx, afero.NewMemMapFs(), bigDir, DumpOpts{MaxBytes: 100})
	if !errors.Is(err, ErrOverlayTooLarge) {
		t.Fatalf("expected ErrOverlayTooLarge, got %v", err)
	}
}

func TestRestoreWhiteoutAndOpaqueXattr(t *testing.T) {
	ctx := context.Background()
	dumpFs := afero.NewMemMapFs()

	// Synthesize an rw-layer batch with a (0,0) S_IFCHR whiteout and an opaque dir.
	bf, err := dumpFs.Create("rw-layer-0.img")
	if err != nil {
		t.Fatal(err)
	}
	bw := bufio.NewWriter(bf)
	if err := writeDelimitedProto(bw, &runc_proto.RWFile{
		Path: "etc/conf.d",
		Mode: syscall.S_IFDIR | 0o755,
		Uid:  uint32(os.Getuid()),
		Gid:  uint32(os.Getgid()),
		Xattrs: map[string]string{
			"trusted.overlay.opaque": base64.StdEncoding.EncodeToString([]byte("y")),
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeDelimitedProto(bw, &runc_proto.RWFile{
		Path:     "etc/deleted.txt",
		Mode:     syscall.S_IFCHR | 0o000,
		Uid:      uint32(os.Getuid()),
		Gid:      uint32(os.Getgid()),
		DevMajor: 0,
		DevMinor: 0,
	}); err != nil {
		t.Fatal(err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	bf.Close()
	if err := afero.WriteFile(dumpFs, DumpRWLayerManifestKey, []byte(`{"total_batches":1}`), 0o644); err != nil {
		t.Fatal(err)
	}

	dst := t.TempDir()
	restored, err := RestoreToUpperDirWithOpts(ctx, dumpFs, dst, RestoreOpts{FuseWhiteoutFallback: true})
	if err != nil || !restored {
		t.Fatalf("RestoreToUpperDirWithOpts: restored=%v err=%v", restored, err)
	}

	// Either mknod(0,0) succeeded (Linux 5.8+ on ext4/tmpfs) OR .wh.deleted.txt fallback was created.
	_, errDev := os.Lstat(filepath.Join(dst, "etc", "deleted.txt"))
	_, errWh := os.Lstat(filepath.Join(dst, "etc", ".wh.deleted.txt"))
	if errDev != nil && errWh != nil {
		t.Fatalf("expected either mknod whiteout or .wh.deleted.txt, got errDev=%v errWh=%v", errDev, errWh)
	}
}

// A read-only directory with entries restores without CAP_DAC_OVERRIDE: the walk visits a
// directory before its children, so its final mode, and its mtime, which a new child
// changes, are set after every entry is written.
func TestRestoreReadOnlyDirectoryWithChildren(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root has CAP_DAC_OVERRIDE; the failure needs an unprivileged restore")
	}
	ctx := context.Background()
	src := t.TempDir()
	ro := filepath.Join(src, "gomod", "cache")
	if err := os.MkdirAll(filepath.Join(ro, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ro, "pkg", "go.mod"), []byte("module x\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(src, "locked")
	if err := os.MkdirAll(filepath.Join(locked, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, d := range []string{filepath.Join(ro, "pkg"), ro, locked} {
		if err := os.Chtimes(d, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	for d, m := range map[string]os.FileMode{filepath.Join(ro, "pkg"): 0o555, ro: 0o555, locked: 0o500} {
		if err := os.Chmod(d, m); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
			if err == nil && info.IsDir() {
				_ = os.Chmod(p, 0o755)
			}
			return nil
		})
	})

	dumpFs := afero.NewMemMapFs()
	if _, err := DumpUpperDir(ctx, dumpFs, src, DumpOpts{}); err != nil {
		t.Fatalf("DumpUpperDir: %v", err)
	}
	dst := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.Walk(dst, func(p string, info os.FileInfo, err error) error {
			if err == nil && info.IsDir() {
				_ = os.Chmod(p, 0o755)
			}
			return nil
		})
	})
	restored, err := RestoreToUpperDir(ctx, dumpFs, dst)
	if err != nil || !restored {
		t.Fatalf("RestoreToUpperDir: restored=%v err=%v", restored, err)
	}

	if b, err := os.ReadFile(filepath.Join(dst, "gomod", "cache", "pkg", "go.mod")); err != nil || string(b) != "module x\n" {
		t.Fatalf("child of a read-only dir: %q err=%v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dst, "locked", "inner")); err != nil {
		t.Fatalf("child of a 0500 dir: %v", err)
	}
	for rel, want := range map[string]os.FileMode{"gomod/cache/pkg": 0o555, "gomod/cache": 0o555, "locked": 0o500} {
		info, err := os.Stat(filepath.Join(dst, rel))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode=%#o want %#o", rel, got, want)
		}
		if rel != "locked" && !info.ModTime().Equal(mtime) {
			t.Errorf("%s mtime=%v want %v", rel, info.ModTime(), mtime)
		}
	}
}

// An unprivileged restore cannot set trusted.overlay.opaque. With the FUSE fallback it sets
// a user.* marker that fuse-overlayfs reads; with StrictOverlayMarkers and no fallback (a
// kernel overlay, which ignores user.* markers) it fails rather than letting lower-layer
// entries reappear; with neither it warns, as before.
func TestRestoreOpaqueMarkerModes(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can set trusted.* xattrs; the fallback needs an unprivileged restore")
	}
	ctx := context.Background()
	dumpFs := afero.NewMemMapFs()
	bf, err := dumpFs.Create("rw-layer-0.img")
	if err != nil {
		t.Fatal(err)
	}
	bw := bufio.NewWriter(bf)
	if err := writeDelimitedProto(bw, &runc_proto.RWFile{
		Path:   "etc/conf.d",
		Mode:   syscall.S_IFDIR | 0o755,
		Uid:    uint32(os.Getuid()),
		Gid:    uint32(os.Getgid()),
		Xattrs: map[string]string{opaqueXattr: base64.StdEncoding.EncodeToString([]byte("y"))},
	}); err != nil {
		t.Fatal(err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	bf.Close()
	if err := afero.WriteFile(dumpFs, DumpRWLayerManifestKey, []byte(`{"total_batches":1}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Kernel overlay: no fallback, strict -> refused.
	if _, err := RestoreToUpperDirWithOpts(ctx, dumpFs, t.TempDir(), RestoreOpts{StrictOverlayMarkers: true}); err == nil {
		t.Fatal("strict restore without the fallback dropped the opaque marker silently")
	}

	// Default (runc root restores): a warning, no error.
	if _, err := RestoreToUpperDirWithOpts(ctx, dumpFs, t.TempDir(), RestoreOpts{}); err != nil {
		t.Fatalf("default restore: %v", err)
	}

	// fuse-overlayfs: the user.* marker is set, when the filesystem takes user.* xattrs.
	dst := t.TempDir()
	if err := unix.Setxattr(dst, "user.cedana.probe", []byte("1"), 0); err != nil {
		t.Skipf("the test filesystem rejects user.* xattrs: %v", err)
	}
	if _, err := RestoreToUpperDirWithOpts(ctx, dumpFs, dst, RestoreOpts{FuseWhiteoutFallback: true, StrictOverlayMarkers: true}); err != nil {
		t.Fatalf("fuse fallback restore: %v", err)
	}
	buf := make([]byte, 8)
	n, err := unix.Lgetxattr(filepath.Join(dst, "etc", "conf.d"), "user.fuseoverlayfs.opaque", buf)
	if err != nil || string(buf[:n]) != "y" {
		t.Fatalf("user.fuseoverlayfs.opaque=%q err=%v, want y", buf[:n], err)
	}
}

func TestIsOpaqueMarker(t *testing.T) {
	for name, want := range map[string]bool{
		"trusted.overlay.opaque":    true,
		"user.overlay.opaque":       true,
		"user.fuseoverlayfs.opaque": false,
		"trusted.overlay.origin":    false,
		"user.mime_type":            false,
	} {
		if got := isOpaqueMarker(name); got != want {
			t.Errorf("isOpaqueMarker(%q)=%v want %v", name, got, want)
		}
	}
}

func TestDumpUpperDirCreates0600FilesOnLocalFs(t *testing.T) {
	srcUpper := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcUpper, "secret.key"), []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	ckptDir := t.TempDir()
	dumpFs := afero.NewBasePathFs(afero.NewOsFs(), ckptDir)

	if _, err := DumpUpperDir(context.Background(), dumpFs, srcUpper, DumpOpts{}); err != nil {
		t.Fatalf("DumpUpperDir: %v", err)
	}
	for _, name := range []string{"rw-layer-0.img", DumpRWLayerManifestKey} {
		info, err := os.Stat(filepath.Join(ckptDir, name))
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("%s mode = %#o, want 0600", name, got)
		}
	}
}

func TestCheckKernelOverlayOpaqueRefusesSubdirWithoutCapSysAdmin(t *testing.T) {
	upper := t.TempDir()
	if err := os.WriteFile(filepath.Join(upper, "plain.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckKernelOverlayOpaque(upper, nil, false); err != nil {
		t.Fatalf("flat upperdir without subdirs should pass: %v", err)
	}
	if err := os.Mkdir(filepath.Join(upper, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckKernelOverlayOpaque(upper, nil, false); !errors.Is(err, ErrTrustedOpaqueDir) {
		t.Fatalf("subdir without CAP_SYS_ADMIN: got %v, want ErrTrustedOpaqueDir", err)
	}
	// When CAP_SYS_ADMIN is held and no trusted.overlay.opaque xattr is set, passes.
	if err := CheckKernelOverlayOpaque(upper, nil, true); err != nil {
		t.Fatalf("subdir with CAP_SYS_ADMIN and no opaque xattr: %v", err)
	}
}

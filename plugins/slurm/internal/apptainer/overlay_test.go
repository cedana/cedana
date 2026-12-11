package apptainer

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestInspectOverlayModesAndRefusals(t *testing.T) {
	origProc := procRoot
	defer func() { procRoot = origProc }()
	procRoot = t.TempDir()

	uid := uint32(os.Getuid())
	starterDir := setupFakeProc(t, procRoot, 300, 1, "starter-suid", uid)
	payloadDir := setupFakeProc(t, procRoot, 301, 300, "python3", uid)
	fuseDir := setupFakeProc(t, procRoot, 302, 300, "fuse-overlayfs", uid)

	// 1. --writable-tmpfs via fuse-overlayfs.
	upperRel := "var/lib/apptainer/mnt/session/tmpfs/upper"
	upperHost := filepath.Join(starterDir, "root", upperRel)
	if err := os.MkdirAll(upperHost, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upperHost, "file.txt"), []byte("hello-overlay"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fuseDir, "cmdline"), []byte("fuse-overlayfs\x00-o\x00lowerdir=/lower,upperdir=/"+upperRel+",workdir=/work\x00/merged\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	fuseMountinfo := "1914 1730 0:115 / / rw,nosuid,nodev - fuse fuse rw,user_id=1001\n"
	// The session tmpfs of starter holds the upper directory of --writable-tmpfs.
	starterMountinfo := "20 1 0:30 / / rw - tmpfs tmpfs rw\n" +
		"21 20 0:31 / /var/lib/apptainer/mnt/session rw - tmpfs tmpfs rw\n" +
		"22 21 0:32 / /var/lib/apptainer/mnt/session/tmpfs rw - tmpfs tmpfs rw\n" +
		"23 21 0:33 / /var/lib/apptainer/mnt/session/overlay-images/0 rw - ext4 /dev/sda1 rw\n"
	if err := os.WriteFile(filepath.Join(starterDir, "mountinfo"), []byte(starterMountinfo), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte(fuseMountinfo), 0o644); err != nil {
		t.Fatal(err)
	}

	spec, err := inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--writable-tmpfs"}})
	if err != nil {
		t.Fatalf("writable-tmpfs: %v", err)
	}
	if spec == nil || spec.Mode != overlayWritableTmpfs || spec.Backend != "fuse-overlayfs" || spec.UpperBytes != 13 {
		t.Fatalf("unexpected writable-tmpfs spec: %+v", spec)
	}

	// Enforce CEDANA_APPTAINER_OVERLAY_MAX_SIZE refusal.
	t.Setenv(overlayMaxSizeEnv, "8")
	_, err = inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--writable-tmpfs"}})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "exceeding limit 8") {
		t.Fatalf("expected oversize refusal, got %v", err)
	}
	t.Setenv(overlayMaxSizeEnv, "")

	// T11: a fuse-overlayfs upperdir= that is not on the session tmpfs of starter is refused,
	// as a process of the job user with the name fuse-overlayfs can give any path.
	etcRel := "var/lib/apptainer/mnt/session/overlay-images/0/upper-etc"
	if err := os.MkdirAll(filepath.Join(starterDir, "root", etcRel), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fuseDir, "cmdline"), []byte("fuse-overlayfs\x00-o\x00upperdir=/"+etcRel+"\x00/merged\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(upperHost); err != nil { // and no fixed session path either
		t.Fatal(err)
	}
	_, err = inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--writable-tmpfs"}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("upperdir not on tmpfs: got %v, want FailedPrecondition", err)
	}
	if err := os.MkdirAll(upperHost, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fuseDir, "cmdline"), []byte("fuse-overlayfs\x00-o\x00lowerdir=/lower,upperdir=/"+upperRel+",workdir=/work\x00/merged\x00"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Kernel overlay backend.
	kernelMountinfo := "1914 1730 0:115 / / rw - overlay overlay rw,lowerdir=/low,upperdir=/" + upperRel + ",workdir=/work\n"
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte(kernelMountinfo), 0o644); err != nil {
		t.Fatal(err)
	}
	spec, err = inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--writable-tmpfs"}})
	if err != nil || spec == nil || spec.Backend != "overlay" {
		t.Fatalf("kernel overlay: spec=%+v err=%v", spec, err)
	}

	// 3. Read-only --overlay <img.ext3>:ro accepted without copying.
	roImg := filepath.Join(t.TempDir(), "ro.ext3")
	if err := os.WriteFile(roImg, []byte("ext3"), 0o644); err != nil {
		t.Fatal(err)
	}
	plainMountinfo := "1914 1730 0:115 / / ro - fuse.squashfuse_ll squashfuse_ll ro\n"
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte(plainMountinfo), 0o644); err != nil {
		t.Fatal(err)
	}
	spec, err = inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--overlay", roImg + ":ro"}})
	if err != nil || spec == nil || spec.Mode != overlayReadOnly || len(spec.ReadOnlyPaths) != 1 {
		t.Fatalf("read-only overlay: spec=%+v err=%v", spec, err)
	}

	// 4. Writable directory --overlay <dir> accepted when it is the live upper directory:
	// starter binds <dir> at overlay-images/0, and fuse-overlayfs names overlay-images/0/upper.
	ovDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ovDir, "upper"), 0o755); err != nil {
		t.Fatal(err)
	}
	imgRel := "var/lib/apptainer/mnt/session/overlay-images/0"
	if err := os.RemoveAll(filepath.Join(starterDir, "root", imgRel)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ovDir, filepath.Join(starterDir, "root", imgRel)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fuseDir, "cmdline"), []byte("fuse-overlayfs\x00-o\x00upperdir=/"+imgRel+"/upper\x00/merged\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte(fuseMountinfo), 0o644); err != nil {
		t.Fatal(err)
	}
	spec, err = inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--bind", "/scratch", "--overlay", ovDir}})
	if err != nil || spec == nil || spec.Mode != overlayWritableDir || spec.OriginalArgIndex != 2 || spec.HostDir != ovDir {
		t.Fatalf("writable dir overlay: spec=%+v err=%v", spec, err)
	}

	// T11: a launch record that names another directory with an upper/ is refused.
	otherDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(otherDir, "upper"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--overlay", otherDir}})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "is not the upper directory of the container") {
		t.Fatalf("recorded dir that is not live: got %v", err)
	}
	// T15: Apptainer resolves a relative --overlay value against the working directory of the
	// launch. The working directory of the engine (here: of the test) is another directory.
	workDir := filepath.Dir(ovDir) // t.TempDir() gives directories with 1 parent
	relDir, err := filepath.Rel(workDir, ovDir)
	if err != nil {
		t.Fatal(err)
	}
	relImg, err := filepath.Rel(workDir, roImg)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--overlay", relImg + ":ro", "--overlay", relDir + "/"},
		{"--overlay=" + relImg + ":ro", "--overlay=" + relDir},
		{"-o" + relImg + ":ro", "-o" + relDir},
	} {
		spec, err = inspectOverlay(301, 300, &launchRecord{WorkDir: workDir, ContainerArgs: args})
		if err != nil || spec == nil || spec.Mode != overlayWritableDir {
			t.Fatalf("relative --overlay %v: spec=%+v err=%v", args, spec, err)
		}
		if spec.HostUpperPath != filepath.Join(ovDir, "upper") || len(spec.ReadOnlyPaths) != 1 || spec.ReadOnlyPaths[0] != roImg {
			t.Fatalf("relative --overlay %v: upper %q, read-only %v, want %q and [%q]", args, spec.HostUpperPath, spec.ReadOnlyPaths, filepath.Join(ovDir, "upper"), roImg)
		}
	}
	// A record without a working directory keeps the value, and the engine does not find it.
	_, err = inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--overlay", relDir}})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "is not accessible") {
		t.Fatalf("relative --overlay without a working directory: got %v", err)
	}

	// The same for a kernel overlay root mount whose upperdir= names another directory.
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte(kernelMountinfo), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--overlay", ovDir}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("kernel overlay with another upperdir: got %v", err)
	}
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte(plainMountinfo), 0o644); err != nil {
		t.Fatal(err)
	}

	// 5. Mutable ext3 --overlay <file> refused.
	_, err = inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--overlay", roImg}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected mutable ext3 refusal, got %v", err)
	}

	// 6. --writable flag refused.
	_, err = inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--writable"}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected --writable refusal, got %v", err)
	}

	// 7. fuse.fuse2fs root refused.
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte("1 2 0:9 / / rw - fuse.fuse2fs fuse2fs rw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = inspectOverlay(301, 300, &launchRecord{})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected fuse2fs refusal, got %v", err)
	}
}

// A restored --writable-tmpfs job runs in a holder with --overlay <stage>. Its launch record
// must keep --writable-tmpfs, so that a second checkpoint is again a temporary overlay that
// restore stages, and not a writable directory that the holder removes when it stops.
func TestRestoredWritableTmpfsCheckpointsAsTmpfs(t *testing.T) {
	origProc := procRoot
	defer func() { procRoot = origProc }()
	procRoot = t.TempDir()

	uid := uint32(os.Getuid())
	starterDir := setupFakeProc(t, procRoot, 300, 1, "starter-suid", uid)
	payloadDir := setupFakeProc(t, procRoot, 301, 300, "python3", uid)
	fuseDir := setupFakeProc(t, procRoot, 302, 300, "fuse-overlayfs", uid)

	stage := filepath.Join(t.TempDir(), ".cedana-ovl-7-abc")
	if err := os.MkdirAll(filepath.Join(stage, "upper"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "upper", "state"), []byte("restored"), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := &containerSpec{
		Subcommand:    "exec",
		ContainerArgs: []string{"--bind", "/scratch", "--writable-tmpfs"},
		ImagePath:     "/img.sif",
		Overlay:       &overlaySpec{Mode: overlayWritableTmpfs, Backend: "fuse-overlayfs"},
	}
	if got := rewriteHolderOverlayArgs(orig.ContainerArgs, orig.Overlay, stage); !slices.Equal(got, []string{"--bind", "/scratch", "--overlay", stage}) {
		t.Fatalf("holder args = %q", got)
	}
	rec := holderLaunchRecord(orig, stage, 7, 300, "/usr/bin/apptainer", nil)
	if !slices.Equal(rec.ContainerArgs, orig.ContainerArgs) || rec.OverlayStageDir != stage {
		t.Fatalf("holder record: args=%q stage=%q", rec.ContainerArgs, rec.OverlayStageDir)
	}
	if other := holderLaunchRecord(&containerSpec{ContainerArgs: []string{"--overlay", "/ov"},
		Overlay: &overlaySpec{Mode: overlayWritableDir, HostDir: "/ov"}}, "", 7, 300, "apptainer", nil); other.OverlayStageDir != "" {
		t.Fatalf("writable-dir holder record has a stage dir %q", other.OverlayStageDir)
	}

	// The holder's fuse-overlayfs mounts <stage>/upper, which starter sees at overlay-images/0.
	imgRel := "var/lib/apptainer/mnt/session/overlay-images/0"
	if err := os.MkdirAll(filepath.Dir(filepath.Join(starterDir, "root", imgRel)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(stage, filepath.Join(starterDir, "root", imgRel)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fuseDir, "cmdline"), []byte("fuse-overlayfs\x00-o\x00upperdir=/"+imgRel+"/upper\x00/merged\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte("1914 1730 0:115 / / rw,nosuid,nodev - fuse fuse rw,user_id=1001\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ov, err := inspectOverlay(301, 300, &rec)
	if err != nil {
		t.Fatalf("inspect restored holder: %v", err)
	}
	if ov.Mode != overlayWritableTmpfs || ov.HostDir != "" || ov.Backend != "fuse-overlayfs" ||
		ov.HostUpperPath != filepath.Join(stage, "upper") || ov.UpperBytes != 8 {
		t.Fatalf("restored holder overlay = %+v", ov)
	}
	// The next restore stages it again, in a new directory.
	next := specFromLaunchRecord(&rec)
	next.Overlay = ov
	if got := rewriteHolderOverlayArgs(next.ContainerArgs, next.Overlay, "/new-stage"); !slices.Equal(got, []string{"--bind", "/scratch", "--overlay", "/new-stage"}) {
		t.Fatalf("second holder args = %q", got)
	}

	// A stage dir that is not the live upper of the container is refused.
	otherStage := t.TempDir()
	if err := os.MkdirAll(filepath.Join(otherStage, "upper"), 0o755); err != nil {
		t.Fatal(err)
	}
	bad := rec
	bad.OverlayStageDir = otherStage
	if _, err := inspectOverlay(301, 300, &bad); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("foreign stage dir: got %v, want FailedPrecondition", err)
	}
	bad.OverlayStageDir = "rel/stage"
	if _, err := inspectOverlay(301, 300, &bad); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("relative stage dir: got %v, want FailedPrecondition", err)
	}
}

package apptainer

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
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

// fakeFuseOverlayJob sets up a starter (300), payload (301) and fuse-overlayfs (302) in
// procRoot whose live upper directory is upper/ of the returned directory. starter binds that
// directory at overlay-images/0, as for --overlay <dir>, or for a holder's stage directory.
func fakeFuseOverlayJob(t *testing.T) string {
	t.Helper()
	uid := uint32(os.Getuid())
	starterDir := setupFakeProc(t, procRoot, 300, 1, "starter-suid", uid)
	payloadDir := setupFakeProc(t, procRoot, 301, 300, "python3", uid)
	fuseDir := setupFakeProc(t, procRoot, 302, 300, "fuse-overlayfs", uid)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "upper"), 0o755); err != nil {
		t.Fatal(err)
	}
	imgRel := "var/lib/apptainer/mnt/session/overlay-images/0"
	if err := os.MkdirAll(filepath.Dir(filepath.Join(starterDir, "root", imgRel)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(starterDir, "root", imgRel)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fuseDir, "cmdline"), []byte("fuse-overlayfs\x00-o\x00upperdir=/"+imgRel+"/upper\x00/merged\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte("1914 1730 0:115 / / rw,nosuid,nodev - fuse fuse rw,user_id=1001\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Apptainer takes --overlay from APPTAINER_OVERLAY too, takes a list of overlays in one
// value, and takes a value on its bool flags. Each form classifies as its plain flag does.
func TestInspectOverlayFlagAndEnvForms(t *testing.T) {
	origProc := procRoot
	defer func() { procRoot = origProc }()
	procRoot = t.TempDir()
	ovDir := fakeFuseOverlayJob(t)
	roImg := filepath.Join(t.TempDir(), "ro.sqfs")
	if err := os.WriteFile(roImg, []byte("img"), 0o644); err != nil {
		t.Fatal(err)
	}

	writableDir := func(name string, rec *launchRecord, wantRO int) {
		t.Helper()
		spec, err := inspectOverlay(301, 300, rec)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if spec == nil || spec.Mode != overlayWritableDir || spec.HostDir != ovDir || len(spec.ReadOnlyPaths) != wantRO {
			t.Fatalf("%s: spec = %+v, want writable-dir %s with %d read-only paths", name, spec, ovDir, wantRO)
		}
	}
	for _, key := range []string{"APPTAINER_OVERLAY", "APPTAINER_OVERLAYIMAGE", "SINGULARITY_OVERLAY", "SINGULARITY_OVERLAYIMAGE"} {
		writableDir(key, &launchRecord{Env: []string{key + "=" + ovDir}}, 0)
	}
	writableDir("env list", &launchRecord{Env: []string{"APPTAINER_OVERLAY=" + roImg + ":ro," + ovDir}}, 1)
	writableDir("same dir in two env vars", &launchRecord{Env: []string{"APPTAINER_OVERLAY=" + ovDir, "SINGULARITY_OVERLAY=" + ovDir}}, 0)
	writableDir("--overlay list", &launchRecord{ContainerArgs: []string{"--overlay", roImg + ":ro," + ovDir}}, 1)
	writableDir("--overlay= list", &launchRecord{ContainerArgs: []string{"--overlay=" + roImg + ":ro," + ovDir}}, 1)

	// A flag wins over the variable, as in Apptainer.
	spec, err := inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--overlay", roImg + ":ro"}, Env: []string{"APPTAINER_OVERLAY=" + ovDir}})
	if err != nil || spec == nil || spec.Mode != overlayReadOnly {
		t.Fatalf("flag over env: spec=%+v err=%v", spec, err)
	}

	refused := func(name string, rec *launchRecord) {
		t.Helper()
		if _, err := inspectOverlay(301, 300, rec); status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("%s: got %v, want FailedPrecondition", name, err)
		}
	}
	refused("--writable=true", &launchRecord{ContainerArgs: []string{"--writable=true"}})
	refused("--writable-tmpfs=maybe", &launchRecord{ContainerArgs: []string{"--writable-tmpfs=maybe"}})
	refused("--writable-tmpfs=true with a writable env overlay", &launchRecord{ContainerArgs: []string{"--writable-tmpfs=true"}, Env: []string{"APPTAINER_OVERLAY=" + ovDir}})
	refused("env overlay file that is not :ro", &launchRecord{Env: []string{"APPTAINER_OVERLAY=" + roImg}})

	// --writable=false and --writable-tmpfs=false turn the env forms off.
	spec, err = inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--writable=false", "--writable-tmpfs=false"},
		Env: []string{"APPTAINER_WRITABLE=1", "APPTAINER_WRITABLE_TMPFS=1"}})
	if err != nil || spec != nil {
		t.Fatalf("bool flags set to false: spec=%+v err=%v", spec, err)
	}
	// --writable-tmpfs=true is --writable-tmpfs: with no session tmpfs upper to find, the
	// dump is refused instead of leaving the upper layer out.
	refused("--writable-tmpfs=true", &launchRecord{ContainerArgs: []string{"--writable-tmpfs=true"}})
}

// A restore holder of a checkpoint whose --writable-tmpfs came from the environment has
// neither the flag nor the variable: its overlay_stage_dir alone marks the temporary overlay.
func TestInspectOverlayStageDirWithoutTmpfsFlag(t *testing.T) {
	origProc := procRoot
	defer func() { procRoot = origProc }()
	procRoot = t.TempDir()
	stage := fakeFuseOverlayJob(t)

	spec, err := inspectOverlay(301, 300, &launchRecord{OverlayStageDir: stage})
	if err != nil {
		t.Fatal(err)
	}
	if spec == nil || spec.Mode != overlayWritableTmpfs || spec.HostUpperPath != filepath.Join(stage, "upper") {
		t.Fatalf("spec = %+v", spec)
	}
}

func TestHolderOverlayEnvAndArgs(t *testing.T) {
	tmpfs := &overlaySpec{Mode: overlayWritableTmpfs}
	if got := rewriteHolderOverlayArgs([]string{"--writable-tmpfs=true", "--bind", "/x"}, tmpfs, "/stage"); !slices.Equal(got, []string{"--bind", "/x", "--overlay", "/stage"}) {
		t.Fatalf("args = %q", got)
	}
	env := []string{"A=1", "APPTAINER_WRITABLE_TMPFS=1", "SINGULARITY_WRITABLE_TMPFS=true", "APPTAINER_WRITABLE_TMPFSX=1"}
	if got := rewriteHolderOverlayEnv(env, tmpfs, "/stage"); !slices.Equal(got, []string{"A=1", "APPTAINER_WRITABLE_TMPFSX=1"}) {
		t.Fatalf("tmpfs env = %q", got)
	}
	for name, tc := range map[string]struct {
		ov    *overlaySpec
		stage string
	}{
		"no stage":     {tmpfs, ""},
		"writable dir": {&overlaySpec{Mode: overlayWritableDir}, "/stage"},
		"no overlay":   {nil, "/stage"},
	} {
		if got := rewriteHolderOverlayEnv(env, tc.ov, tc.stage); !slices.Equal(got, env) {
			t.Fatalf("%s: env = %q, want it unchanged", name, got)
		}
	}
}

func TestReadProcMountinfoUnescapes(t *testing.T) {
	origProc := procRoot
	defer func() { procRoot = origProc }()
	procRoot = t.TempDir()
	dir := setupFakeProc(t, procRoot, 500, 1, "x", uint32(os.Getuid()))
	mi := `30 1 0:40 / /scratch/my\040dir rw - tmpfs tmpfs rw
31 1 0:41 / / rw - overlay overlay rw,lowerdir=/l,upperdir=/s/a\040b\054c/upper,workdir=/s/w
`
	if err := os.WriteFile(filepath.Join(dir, "mountinfo"), []byte(mi), 0o644); err != nil {
		t.Fatal(err)
	}
	mounts, err := readProcMountinfo(500)
	if err != nil {
		t.Fatal(err)
	}
	if mounts[0].Mountpoint != "/scratch/my dir" {
		t.Fatalf("mountpoint = %q", mounts[0].Mountpoint)
	}
	root, _ := rootMount(mounts)
	if got := overlayUpperOpt(root); got != "/s/a b,c/upper" {
		t.Fatalf("upperdir = %q", got)
	}
	if !onTmpfs(500, "/scratch/my dir/file") {
		t.Fatal("onTmpfs: path below an escaped mount point is not on tmpfs")
	}
}

// A squashfs image is a read-only overlay with or without :ro; another image file without
// :ro is refused. A FIFO is refused without being opened.
func TestInspectOverlaySquashfsWithoutRO(t *testing.T) {
	origProc := procRoot
	defer func() { procRoot = origProc }()
	procRoot = t.TempDir()
	fakeFuseOverlayJob(t)
	dir := t.TempDir()
	sqfs := filepath.Join(dir, "data.sqfs")
	if err := os.WriteFile(sqfs, []byte("hsqs\x00\x00rest-of-superblock"), 0o644); err != nil {
		t.Fatal(err)
	}
	ext3 := filepath.Join(dir, "data.img")
	if err := os.WriteFile(ext3, make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}

	for name, rec := range map[string]*launchRecord{
		"env":  {Env: []string{"APPTAINER_OVERLAY=" + sqfs}},
		"flag": {ContainerArgs: []string{"--overlay", sqfs}},
	} {
		spec, err := inspectOverlay(301, 300, rec)
		if err != nil || spec == nil || spec.Mode != overlayReadOnly || !slices.Equal(spec.ReadOnlyPaths, []string{sqfs}) {
			t.Fatalf("%s: spec=%+v err=%v", name, spec, err)
		}
	}
	for name, p := range map[string]string{"ext3": ext3, "fifo": fifo} {
		if _, err := inspectOverlay(301, 300, &launchRecord{Env: []string{"APPTAINER_OVERLAY=" + p}}); status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("%s: got %v, want FailedPrecondition", name, err)
		}
	}
}

// A --writable-tmpfs checkpoint whose read-only overlays came from APPTAINER_OVERLAY: the
// holder gets them as --overlay flags before its stage directory, because a flag makes
// Apptainer ignore the variable. Its launch record keeps the variable, so the next dump
// finds the same overlays.
func TestHolderKeepsEnvReadOnlyOverlays(t *testing.T) {
	ov := &overlaySpec{Mode: overlayWritableTmpfs, ReadOnlyPaths: []string{"/d/a.sqfs", "/d/b.img"}}
	args := rewriteHolderOverlayArgs([]string{"--writable-tmpfs", "--bind", "/x"}, ov, "/stage")
	want := []string{"--bind", "/x", "--overlay", "/d/a.sqfs:ro", "--overlay", "/d/b.img:ro", "--overlay", "/stage"}
	if !slices.Equal(args, want) {
		t.Fatalf("args = %q, want %q", args, want)
	}
	// Read-only overlays given as flags stay where they are and are not added twice.
	for _, flag := range [][]string{{"--overlay", "/d/a.sqfs:ro"}, {"--overlay=/d/a.sqfs:ro"}, {"-o", "/d/a.sqfs:ro"}, {"-o/d/a.sqfs:ro"}} {
		orig := append(append([]string{}, flag...), "--writable-tmpfs")
		if got := rewriteHolderOverlayArgs(orig, ov, "/stage"); !slices.Equal(got, append(append([]string{}, flag...), "--overlay", "/stage")) {
			t.Fatalf("flag form %q: args = %q", flag, got)
		}
	}

	env := []string{"A=1", "APPTAINER_OVERLAY=/d/a.sqfs:ro", "SINGULARITY_OVERLAYIMAGE=/d/b.img:ro", "APPTAINER_WRITABLE_TMPFS=1"}
	if got := rewriteHolderOverlayEnv(env, ov, "/stage"); !slices.Equal(got, []string{"A=1"}) {
		t.Fatalf("holder env = %q", got)
	}
	if got := rewriteHolderOverlayEnv(env, &overlaySpec{Mode: overlayReadOnly, ReadOnlyPaths: ov.ReadOnlyPaths}, ""); !slices.Equal(got, env) {
		t.Fatalf("read-only mode env = %q, want it unchanged", got)
	}
	rec := holderLaunchRecord(&containerSpec{ContainerArgs: []string{"--writable-tmpfs"}, Env: env, Overlay: ov}, "/stage", 7, 300, "apptainer", env)
	if !slices.Equal(rec.Env, env) || !slices.Equal(rec.ContainerArgs, []string{"--writable-tmpfs"}) {
		t.Fatalf("record env=%q args=%q", rec.Env, rec.ContainerArgs)
	}
}

// The next dump of that holder reads the read-only overlays and the temporary overlay back.
func TestRedumpOfHolderWithEnvReadOnlyOverlay(t *testing.T) {
	origProc := procRoot
	defer func() { procRoot = origProc }()
	procRoot = t.TempDir()
	stage := fakeFuseOverlayJob(t)
	sqfs := filepath.Join(t.TempDir(), "a.sqfs")
	if err := os.WriteFile(sqfs, []byte("hsqs...."), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := &launchRecord{Env: []string{"APPTAINER_OVERLAY=" + sqfs + ":ro", "APPTAINER_WRITABLE_TMPFS=1"}, OverlayStageDir: stage}
	spec, err := inspectOverlay(301, 300, rec)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Mode != overlayWritableTmpfs || !slices.Equal(spec.ReadOnlyPaths, []string{sqfs}) || spec.HostUpperPath != filepath.Join(stage, "upper") {
		t.Fatalf("spec = %+v", spec)
	}
}

// Apptainer takes one environment variable per flag: the first that is set, among the
// APPTAINER_ keys before the SINGULARITY_ ones, and the first entry of a key set twice.
func TestFirstEnvValue(t *testing.T) {
	keys := []string{"APPTAINER_OVERLAY", "APPTAINER_OVERLAYIMAGE", "SINGULARITY_OVERLAY", "SINGULARITY_OVERLAYIMAGE"}
	for _, tc := range []struct {
		env  []string
		want string
		ok   bool
	}{
		{nil, "", false},
		{[]string{"SINGULARITY_OVERLAY=/b", "APPTAINER_OVERLAY=/a"}, "/a", true},
		{[]string{"APPTAINER_OVERLAYIMAGE=/i", "APPTAINER_OVERLAY=/a"}, "/a", true},
		{[]string{"SINGULARITY_OVERLAYIMAGE=/si", "APPTAINER_OVERLAYIMAGE=/i"}, "/i", true},
		// A set but empty APPTAINER_X turns SINGULARITY_X off, and no other key.
		{[]string{"APPTAINER_OVERLAY=", "SINGULARITY_OVERLAY=/b"}, "", false},
		{[]string{"APPTAINER_OVERLAY=", "APPTAINER_OVERLAYIMAGE=/i"}, "/i", true},
		{[]string{"APPTAINER_OVERLAY=", "SINGULARITY_OVERLAY=/b", "SINGULARITY_OVERLAYIMAGE=/si"}, "/si", true},
		{[]string{"APPTAINER_OVERLAYIMAGE= ", "SINGULARITY_OVERLAYIMAGE=/si", "SINGULARITY_OVERLAY=/b"}, "/b", true},
		{[]string{"APPTAINER_OVERLAY=/a1", "APPTAINER_OVERLAY=/a2"}, "/a1", true},
	} {
		got, ok := firstEnvValue(tc.env, keys...)
		if got != tc.want || ok != tc.ok {
			t.Errorf("firstEnvValue(%q) = %q, %v; want %q, %v", tc.env, got, ok, tc.want, tc.ok)
		}
	}
	if hasEnvTruthy([]string{"APPTAINER_WRITABLE_TMPFS=0", "SINGULARITY_WRITABLE_TMPFS=1"}, "APPTAINER_WRITABLE_TMPFS", "SINGULARITY_WRITABLE_TMPFS") {
		t.Error("APPTAINER_WRITABLE_TMPFS=0 did not win over SINGULARITY_WRITABLE_TMPFS=1")
	}
	if hasEnvTruthy([]string{"APPTAINER_WRITABLE_TMPFS=", "SINGULARITY_WRITABLE_TMPFS=1"}, "APPTAINER_WRITABLE_TMPFS", "SINGULARITY_WRITABLE_TMPFS") {
		t.Error("an empty APPTAINER_WRITABLE_TMPFS did not turn SINGULARITY_WRITABLE_TMPFS off")
	}
	if !hasEnvTruthy([]string{"SINGULARITY_WRITABLE_TMPFS=true"}, "APPTAINER_WRITABLE_TMPFS", "SINGULARITY_WRITABLE_TMPFS") {
		t.Error("SINGULARITY_WRITABLE_TMPFS=true alone is not true")
	}
}

// With conflicting overlay variables, the checkpoint records, and the restore holder mounts,
// only the overlays of the variable that Apptainer applied.
func TestConflictingOverlayEnvRecordsOnlyApplied(t *testing.T) {
	origProc := procRoot
	defer func() { procRoot = origProc }()
	procRoot = t.TempDir()
	stage := fakeFuseOverlayJob(t)
	dir := t.TempDir()
	var imgs [3]string
	for i, name := range []string{"a.sqfs", "b.sqfs", "i.sqfs"} {
		imgs[i] = filepath.Join(dir, name)
		if err := os.WriteFile(imgs[i], []byte("hsqs...."), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, env := range map[string][]string{
		"APPTAINER_ and SINGULARITY_": {"SINGULARITY_OVERLAY=" + imgs[1] + ":ro", "APPTAINER_OVERLAY=" + imgs[0] + ":ro"},
		"OVERLAY and OVERLAYIMAGE":    {"APPTAINER_OVERLAYIMAGE=" + imgs[2] + ":ro", "APPTAINER_OVERLAY=" + imgs[0] + ":ro"},
	} {
		rec := &launchRecord{Env: append(env, "APPTAINER_WRITABLE_TMPFS=1"), OverlayStageDir: stage}
		spec, err := inspectOverlay(301, 300, rec)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if spec.Mode != overlayWritableTmpfs || !slices.Equal(spec.ReadOnlyPaths, []string{imgs[0]}) {
			t.Fatalf("%s: spec = %+v, want only %s", name, spec, imgs[0])
		}
		args := rewriteHolderOverlayArgs(nil, spec, "/new-stage")
		if !slices.Equal(args, []string{"--overlay", imgs[0] + ":ro", "--overlay", "/new-stage"}) {
			t.Fatalf("%s: holder args = %q", name, args)
		}
	}
}

func TestOverlaySkipMountsDerivedFromMountinfo(t *testing.T) {
	origProc := procRoot
	defer func() { procRoot = origProc }()
	procRoot = t.TempDir()

	uid := uint32(os.Getuid())
	starterDir := setupFakeProc(t, procRoot, 300, 1, "starter-suid", uid)
	payloadDir := setupFakeProc(t, procRoot, 301, 300, "python3", uid)
	fuseDir := setupFakeProc(t, procRoot, 302, 300, "fuse-overlayfs", uid)

	upperRel := "var/lib/apptainer/mnt/session/tmpfs/upper"
	upperHost := filepath.Join(starterDir, "root", upperRel)
	if err := os.MkdirAll(filepath.Join(upperHost, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upperHost, "tmp", "payload.dat"), []byte("1234567890"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fuseDir, "cmdline"), []byte("fuse-overlayfs\x00-o\x00lowerdir=/lower,upperdir=/"+upperRel+",workdir=/work\x00/merged\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	starterMountinfo := "20 1 0:30 / / rw - tmpfs tmpfs rw\n" +
		"22 20 0:32 / /var/lib/apptainer/mnt/session/tmpfs rw - tmpfs tmpfs rw\n"
	if err := os.WriteFile(filepath.Join(starterDir, "mountinfo"), []byte(starterMountinfo), 0o644); err != nil {
		t.Fatal(err)
	}

	// Case 1: --no-mount tmp (no separate /tmp mount in payload mountinfo) -> /tmp is preserved.
	noTmpMountinfo := "1914 1730 0:115 / / rw - fuse fuse rw,user_id=1001\n"
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte(noTmpMountinfo), 0o644); err != nil {
		t.Fatal(err)
	}
	spec, err := inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--writable-tmpfs"}})
	if err != nil {
		t.Fatalf("no-mount tmp inspectOverlay: %v", err)
	}
	if slices.Contains(spec.SkipMounts, "/tmp") || spec.UpperBytes != 10 {
		t.Fatalf("expected /tmp NOT skipped and UpperBytes=10, got skips=%v bytes=%d", spec.SkipMounts, spec.UpperBytes)
	}

	// Case 2: default Apptainer (`mount tmp = yes`, separate /tmp mount) -> /tmp is skipped.
	withTmpMountinfo := noTmpMountinfo + "1915 1914 0:116 / /tmp rw - tmpfs tmpfs rw\n"
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte(withTmpMountinfo), 0o644); err != nil {
		t.Fatal(err)
	}
	spec, err = inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--writable-tmpfs"}})
	if err != nil {
		t.Fatalf("with-tmp inspectOverlay: %v", err)
	}
	if !slices.Contains(spec.SkipMounts, "/tmp") || spec.UpperBytes != 0 {
		t.Fatalf("expected /tmp skipped and UpperBytes=0, got skips=%v bytes=%d", spec.SkipMounts, spec.UpperBytes)
	}
}

func TestKernelOverlayWithoutUserXattrRefusesUnverifiableSubdir(t *testing.T) {
	origProc, origCap := procRoot, hasCapSysAdminFn
	defer func() {
		procRoot = origProc
		hasCapSysAdminFn = origCap
	}()
	procRoot = t.TempDir()
	hasCapSysAdminFn = func() bool { return false }

	uid := uint32(os.Getuid())
	starterDir := setupFakeProc(t, procRoot, 300, 1, "starter-suid", uid)
	payloadDir := setupFakeProc(t, procRoot, 301, 300, "python3", uid)
	upperRel := "var/lib/apptainer/mnt/session/tmpfs/upper"
	upperHost := filepath.Join(starterDir, "root", upperRel)
	if err := os.MkdirAll(filepath.Join(upperHost, "etc", "conf.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	kernelNoUserXattr := "1914 1730 0:115 / / rw - overlay overlay rw,lowerdir=/low,upperdir=/" + upperRel + ",workdir=/work\n"
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte(kernelNoUserXattr), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--writable-tmpfs"}})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "userxattr") {
		t.Fatalf("kernel overlay without userxattr/CAP_SYS_ADMIN: got %v, want FailedPrecondition mentioning userxattr", err)
	}

	// With userxattr enabled, unprivileged inspection succeeds.
	kernelWithUserXattr := "1914 1730 0:115 / / rw - overlay overlay rw,lowerdir=/low,upperdir=/" + upperRel + ",workdir=/work,userxattr\n"
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte(kernelWithUserXattr), 0o644); err != nil {
		t.Fatal(err)
	}
	spec, err := inspectOverlay(301, 300, &launchRecord{ContainerArgs: []string{"--writable-tmpfs"}})
	if err != nil || spec == nil || spec.KernelNoUserXattr {
		t.Fatalf("kernel overlay with userxattr: spec=%+v err=%v", spec, err)
	}
}

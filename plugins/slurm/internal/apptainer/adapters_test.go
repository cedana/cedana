package apptainer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	slurmpb "buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/slurm"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/config"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/keys"
	"github.com/cedana/cedana/pkg/overlay"
	"github.com/cedana/cedana/pkg/types"
	"github.com/spf13/afero"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func setupTrustedApptainerConfig(t *testing.T, enabled bool, ownerUID uint32) {
	t.Helper()
	dir := t.TempDir()
	_ = os.Chmod(dir, 0o755)
	p := filepath.Join(dir, "config.json")
	content := `{"slurm":{"apptainer":false,"apptainer_allow_chroot_fallback":false}}`
	if enabled {
		content = `{"slurm":{"apptainer":true,"apptainer_allow_chroot_fallback":true}}`
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(p, 0o644)
	t.Cleanup(config.SetApptainerConfigForTest(p, ownerUID))
}

func setupFakeCriuBundle(t *testing.T, dir string, ownerUID uint32) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(dir, 0o755)
	files := []struct {
		key, name string
		mode      os.FileMode
	}{
		{"criu_real", "criu.real", 0o755},
		{"root_shim", "lib/libcedana-root.so", 0o755},
		{"apptainer_shim", "apptainer-shim", 0o755},
	}
	var sb strings.Builder
	for _, f := range files {
		p := filepath.Join(dir, f.name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), f.mode); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(p, f.mode)
		var st syscall.Stat_t
		if err := syscall.Lstat(p, &st); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&sb, "%s %d %d %d\n", f.key, st.Ino, st.Size, st.Mtim.Sec)
	}
	hp := filepath.Join(dir, "holder-pause")
	if err := os.WriteFile(hp, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(hp, 0o755)
	stamp := filepath.Join(dir, "bundle.stamp")
	if err := os.WriteFile(stamp, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(stamp, 0o644)
	origDir, origUID := criuBundleDir, bundleStampOwnerUID
	criuBundleDir = dir
	bundleStampOwnerUID = ownerUID
	t.Cleanup(func() {
		criuBundleDir = origDir
		bundleStampOwnerUID = origUID
	})
	return dir
}

func TestPrepareApptainerForDumpStopAndResumeCoordination(t *testing.T) {
	origProc, origRec, origNs, origSig, origWait := procRoot, recordDir, nsenterPath, signalProcessFn, starterWaitMax
	defer func() {
		procRoot, recordDir, nsenterPath, signalProcessFn, starterWaitMax = origProc, origRec, origNs, origSig, origWait
	}()

	procRoot = t.TempDir()
	recordDir = t.TempDir()
	starterWaitMax = 50 * time.Millisecond
	setupTrustedApptainerConfig(t, true, uint32(os.Getuid()))
	setupFakeCriuBundle(t, filepath.Join(t.TempDir(), "criu-bundle"), uint32(os.Getuid()))

	fakeNsenter := filepath.Join(t.TempDir(), "cedana-nsenter")
	if err := os.WriteFile(fakeNsenter, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	nsenterPath = fakeNsenter

	uid := uint32(os.Getuid())
	// The outer shell is below the task wrapper, so the adapter may stop and kill it.
	setupFakeProc(t, procRoot, 499, 1, "cedana-slurm-ta", uid)
	shellDir := setupFakeProc(t, procRoot, 500, 499, "bash", uid)
	starterDir := setupFakeProc(t, procRoot, 501, 500, "starter-suid", uid)
	payloadDir := setupFakeProc(t, procRoot, 502, 501, "python3", uid)
	baseNs := map[string]string{
		"pid":  "pid:[1000]",
		"ipc":  "ipc:[1001]",
		"uts":  "uts:[1002]",
		"net":  "net:[1003]",
		"user": "user:[1004]",
	}
	setFakeNsLinks(t, shellDir, baseNs)
	setFakeNsLinks(t, payloadDir, baseNs)
	if err := os.WriteFile(filepath.Join(payloadDir, "mountinfo"), []byte("1 2 0:9 / / ro - fuse.squashfuse_ll squashfuse_ll ro\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sif := filepath.Join(t.TempDir(), "job.sif")
	if err := os.WriteFile(sif, []byte("sif"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := launchRecord{
		Version:       1,
		JobID:         "700",
		StarterPID:    501,
		Binary:        "/usr/bin/apptainer",
		Subcommand:    "exec",
		ContainerArgs: []string{"--bind", "/scratch/u"},
		ImagePath:     sif,
		PayloadArgv:   []string{"python3", "run.py"},
		WorkDir:       "/tmp",
	}
	raw, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(recordDir, "cedana-apptainer-700-501.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Case A: stop-dump succeeds -> SIGSTOP shell, wait starter exit, SIGKILL shell.
	type sigRec struct {
		pid int
		sig syscall.Signal
	}
	var gotSigs []sigRec
	signalProcessFn = func(pid int, sig syscall.Signal) error {
		gotSigs = append(gotSigs, sigRec{pid, sig})
		return nil
	}

	dumpFs := newStreamLikeFs() // the spec must be written once, with Create
	cb := &criu_client.NotifyCallbackMulti{}
	opts := types.Opts{
		CRIU:         criu_client.MakeCriu(),
		CRIUCallback: cb,
		DumpFs:       dumpFs,
	}
	req := &daemon.DumpReq{
		Criu: &criu_proto.CriuOpts{
			ImagesDir:    proto.String("/host/ckpt"),
			LeaveRunning: proto.Bool(false),
		},
		Details: &daemon.Details{
			Slurm: &slurmpb.Slurm{JobID: 700, PID: 502},
		},
	}

	var entersMnt, gpuAncestor bool
	handler := PrepareApptainerForDump(func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (func() <-chan int, error) {
		entersMnt = opts.CRIU.EntersNamespace("mnt")
		gpuAncestor, _ = ctx.Value(keys.GPU_ATTACHED_ANCESTOR_CONTEXT_KEY).(bool)
		if err := cb.InitializeDump(ctx, req.Criu); err != nil {
			return nil, err
		}
		// Simulate starter exiting once CRIU kills payload.
		_ = os.RemoveAll(starterDir)
		if err := cb.FinalizeDump(ctx, req.Criu, nil); err != nil {
			return nil, err
		}
		return nil, nil
	})
	if _, err := handler(context.Background(), opts, &daemon.DumpResp{State: &daemon.ProcessState{UIDs: []uint32{uid}, GIDs: []uint32{uid}}}, req); err != nil {
		t.Fatalf("stop-dump success path: %v", err)
	}
	if !entersMnt {
		t.Fatal("CRIU launcher does not report entering mnt namespace")
	}
	if !gpuAncestor {
		t.Fatal("Apptainer dump does not ask the GPU adapters for the batch shell's controller")
	}
	wantSigs := []sigRec{{500, syscall.SIGSTOP}, {500, syscall.SIGKILL}}
	if !slices.Equal(gotSigs, wantSigs) {
		t.Fatalf("signals on success=%+v want %+v", gotSigs, wantSigs)
	}
	spec, err := loadSpecFromDump(dumpFs)
	if err != nil || spec == nil || spec.ImagePath != sif || spec.CriuMode != criuModeChrootFallback {
		t.Fatalf("saved spec=%+v err=%v", spec, err)
	}

	// Case B: stop-dump fails -> SIGSTOP shell, then SIGCONT shell!
	setupFakeProc(t, procRoot, 501, 500, "starter-suid", uid)
	gotSigs = nil
	cb2 := &criu_client.NotifyCallbackMulti{}
	opts.CRIUCallback = cb2
	opts.DumpFs = newStreamLikeFs() // each dump has its own filesystem
	handlerFail := PrepareApptainerForDump(func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (func() <-chan int, error) {
		_ = cb2.InitializeDump(ctx, req.Criu)
		_ = cb2.FinalizeDump(ctx, req.Criu, errors.New("criu dump failed"))
		return nil, errors.New("criu dump failed")
	})
	if _, err := handlerFail(context.Background(), opts, &daemon.DumpResp{State: &daemon.ProcessState{UIDs: []uint32{uid}, GIDs: []uint32{uid}}}, req); err == nil {
		t.Fatal("expected error from failing next")
	}
	wantFailSigs := []sigRec{{500, syscall.SIGSTOP}, {500, syscall.SIGCONT}}
	if !slices.Equal(gotSigs, wantFailSigs) {
		t.Fatalf("signals on failure=%+v want %+v", gotSigs, wantFailSigs)
	}
}

func TestRewriteHolderOverlayArgsAndStageOverlay(t *testing.T) {
	// Writable tmpfs rewrite.
	got := rewriteHolderOverlayArgs([]string{"--bind", "/scratch", "--writable-tmpfs", "--contain"}, &overlaySpec{Mode: overlayWritableTmpfs}, "/dev/shm/.cedana-ovl-1-abc")
	want := []string{"--bind", "/scratch", "--contain", "--overlay", "/dev/shm/.cedana-ovl-1-abc"}
	if !slices.Equal(got, want) {
		t.Fatalf("writable-tmpfs rewrite=%v want %v", got, want)
	}

	// A writable --overlay <dir> is restored in place: the holder keeps the user's directory.
	orig := []string{"--overlay", "/ro/layer.img:ro", "--overlay", "/orig/dir"}
	got = rewriteHolderOverlayArgs(orig, &overlaySpec{Mode: overlayWritableDir, OriginalArgIndex: 2, HostDir: "/orig/dir"}, "")
	if !slices.Equal(got, orig) {
		t.Fatalf("writable-dir args=%v want unchanged %v", got, orig)
	}

	// stageOverlayForRestore round-trip from dumped upperdir.
	ctx := context.Background()
	srcUpper := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcUpper, "note.txt"), []byte("restored-from-rw-layer"), 0o644); err != nil {
		t.Fatal(err)
	}
	dumpFs := afero.NewMemMapFs()
	written, err := overlay.DumpUpperDir(ctx, dumpFs, srcUpper, overlay.DumpOpts{})
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv(overlayStageDirEnv, t.TempDir())
	stageDir, err := stageOverlayForRestore(ctx, dumpFs, &overlaySpec{Mode: overlayWritableTmpfs, UpperBytes: written}, 42)
	if err != nil {
		t.Fatalf("stageOverlayForRestore: %v", err)
	}
	defer os.RemoveAll(stageDir)

	data, err := os.ReadFile(filepath.Join(stageDir, "upper", "note.txt"))
	if err != nil || string(data) != "restored-from-rw-layer" {
		t.Fatalf("staged file=%q err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(stageDir, "work")); err != nil {
		t.Fatalf("missing work dir in stage: %v", err)
	}

	// Missing rw-layer.manifest must fail stageOverlayForRestore rather than returning an empty upperdir.
	stageParent := t.TempDir()
	t.Setenv(overlayStageDirEnv, stageParent)
	emptyDumpFs := afero.NewMemMapFs()
	badStage, err := stageOverlayForRestore(ctx, emptyDumpFs, &overlaySpec{Mode: overlayWritableTmpfs, UpperBytes: 64}, 99)
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition for missing rw-layer.manifest, got stage=%q err=%v", badStage, err)
	}
	entries, rerr := os.ReadDir(stageParent)
	if rerr != nil || len(entries) != 0 {
		t.Fatalf("expected failed stage directory to be cleaned up, entries=%v err=%v", entries, rerr)
	}
}

func TestStartHolderForRestoreLifecycle(t *testing.T) {
	origNs, origRec := nsenterPath, recordDir
	defer func() {
		nsenterPath, recordDir = origNs, origRec
	}()

	tmp := t.TempDir()
	recordDir = tmp
	nsenterPath = filepath.Join(tmp, "cedana-nsenter")
	if err := os.WriteFile(nsenterPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	setupTrustedApptainerConfig(t, true, uint32(os.Getuid()))
	setupFakeCriuBundle(t, filepath.Join(tmp, "criu-bundle"), uint32(os.Getuid()))

	// Fake apptainer binary that locates the bound ready dir from -B <dir>:/dev/shm/.cedana-holder-ready,
	// writes its PID to <dir>/pid, and sleeps until SIGTERM.
	fakeApptainer := filepath.Join(tmp, "apptainer")
	script := `#!/bin/sh
READY_DIR=""
prev=""
for a in "$@"; do
  if [ "$prev" = "-B" ]; then
    case "$a" in
      *:/.cedana-ready) READY_DIR="${a%%:*}" ;;
    esac
  fi
  prev="$a"
done
echo $$ > "$READY_DIR/pid"
trap 'exit 0' TERM INT
while true; do sleep 0.05; done
`
	if err := os.WriteFile(fakeApptainer, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	sif := filepath.Join(tmp, "app.sif")
	if err := os.WriteFile(sif, []byte("sif"), 0o644); err != nil {
		t.Fatal(err)
	}

	dumpFs := afero.NewMemMapFs()
	spec := &containerSpec{
		Version:       1,
		Binary:        fakeApptainer,
		Subcommand:    "exec",
		ContainerArgs: []string{"--bind", "/scratch"},
		ImagePath:     sif,
		WorkDir:       tmp,
	}
	if err := saveSpecToDump(dumpFs, spec); err != nil {
		t.Fatal(err)
	}

	opts := types.Opts{
		CRIU:   criu_client.MakeCriu(),
		DumpFs: dumpFs,
	}
	req := &daemon.RestoreReq{
		Criu: &criu_proto.CriuOpts{ImagesDir: proto.String(tmp)},
		Details: &daemon.Details{
			Slurm: &slurmpb.Slurm{JobID: 800},
		},
	}

	payloadExit := make(chan int, 1)
	var holderPID uint32
	handler := StartHolderForRestore(func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (func() <-chan int, error) {
		holderPID = req.Details.Slurm.PID
		// Verify holder is alive while payload runs.
		if err := syscall.Kill(int(holderPID), 0); err != nil {
			t.Errorf("holder pid %d not alive during restore: %v", holderPID, err)
		}
		resp.PID = 98765
		return func() <-chan int { return payloadExit }, nil
	})

	codeFn, err := handler(context.Background(), opts, &daemon.RestoreResp{}, req)
	if err != nil {
		t.Fatalf("StartHolderForRestore: %v", err)
	}
	if holderPID == 0 {
		t.Fatal("expected non-zero holderPID")
	}
	if req.Details.Slurm.PID != 0 {
		t.Fatalf("req.Details.Slurm.PID = %d, want restored original 0 (not holder PID %d or exited payload PID)", req.Details.Slurm.PID, holderPID)
	}

	// Holder must STILL be alive before payload exits!
	if err := syscall.Kill(int(holderPID), 0); err != nil {
		t.Fatalf("holder died prematurely before payload exit: %v", err)
	}

	// Signal payload exit -> holder should be stopped and exit code propagated.
	payloadExit <- 7
	close(payloadExit)

	select {
	case ec := <-codeFn():
		if ec != 7 {
			t.Fatalf("exit code=%d want 7", ec)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for wrapped exit code")
	}

	// Confirm holder has exited.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(int(holderPID), 0); err != nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("holder pid %d still alive after payload exit", holderPID)
}

func TestLookupLaunchForRestoredHolderByMntNs(t *testing.T) {
	origProc, origRec := procRoot, recordDir
	defer func() {
		procRoot, recordDir = origProc, origRec
	}()
	procRoot = t.TempDir()
	recordDir = t.TempDir()

	uid := uint32(os.Getuid())
	// Engine PID 900 spawns holder starter PID 901 (with child holder-pause PID 902)
	// AND restored payload PID 903 as a sibling of 901.
	setupFakeProc(t, procRoot, 900, 1, "cedana", uid)
	setupFakeProc(t, procRoot, 901, 900, "starter-suid", uid)
	holderPauseDir := setupFakeProc(t, procRoot, 902, 901, "holder-pause", uid)
	restoredPayloadDir := setupFakeProc(t, procRoot, 903, 900, "python3", uid)

	setFakeNsLinks(t, holderPauseDir, map[string]string{"mnt": "mnt:[7777]"})
	setFakeNsLinks(t, restoredPayloadDir, map[string]string{"mnt": "mnt:[7777]"})

	rec := launchRecord{
		Version:       1,
		JobID:         "1234",
		StarterPID:    901,
		Binary:        "/usr/bin/apptainer",
		Subcommand:    "exec",
		ContainerArgs: []string{"--overlay", "/tmp/staged-ovl"},
		ImagePath:     "/data/app.sif",
	}
	raw, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(recordDir, "cedana-apptainer-1234-901.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	gotRec, starterPID, shellPID, err := lookupLaunchForPayload(903, 1234)
	if err != nil {
		t.Fatalf("lookupLaunchForPayload restored sibling: %v", err)
	}
	if gotRec == nil || starterPID != 901 || shellPID != 0 || gotRec.ImagePath != "/data/app.sif" {
		t.Fatalf("unexpected lookup result: rec=%+v starter=%d shell=%d", gotRec, starterPID, shellPID)
	}
}

// A writable --overlay <dir> is restored into the user's directory, not into a stage dir
// that the job's end deletes. The upper layer that the original job left is kept aside, and
// a failed restore puts it back.
func TestRestoreOverlayIntoHostDir(t *testing.T) {
	ctx := context.Background()
	srcUpper := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcUpper, "state.txt"), []byte("tick=10"), 0o644); err != nil {
		t.Fatal(err)
	}
	dumpFs := afero.NewMemMapFs()
	if _, err := overlay.DumpUpperDir(ctx, dumpFs, srcUpper, overlay.DumpOpts{}); err != nil {
		t.Fatal(err)
	}

	// The original job wrote past the dump before it ended.
	ovDir := t.TempDir()
	for _, d := range []string{"upper", "work"} {
		if err := os.Mkdir(filepath.Join(ovDir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ovDir, "upper", "state.txt"), []byte("tick=42"), 0o644); err != nil {
		t.Fatal(err)
	}
	spec := &overlaySpec{Mode: overlayWritableDir, Backend: "fuse-overlayfs", HostDir: ovDir}
	if _, err := restoreOverlayIntoHostDir(ctx, dumpFs, spec); err != nil {
		t.Fatalf("restoreOverlayIntoHostDir: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(ovDir, "upper", "state.txt")); err != nil || string(b) != "tick=10" {
		t.Fatalf("upper state=%q err=%v, want the checkpoint's tick=10", b, err)
	}
	backups, _ := filepath.Glob(filepath.Join(ovDir, "upper.cedana-prerestore-*"))
	if len(backups) != 1 {
		t.Fatalf("backups=%v, want the original upper kept", backups)
	}
	if b, err := os.ReadFile(filepath.Join(backups[0], "state.txt")); err != nil || string(b) != "tick=42" {
		t.Fatalf("kept upper state=%q err=%v", b, err)
	}

	// An empty upper leaves no backup behind.
	emptyDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(emptyDir, "upper"), 0o755); err != nil {
		t.Fatal(err)
	}
	spec.HostDir = emptyDir
	if _, err := restoreOverlayIntoHostDir(ctx, dumpFs, spec); err != nil {
		t.Fatalf("restoreOverlayIntoHostDir (empty upper): %v", err)
	}
	if backups, _ := filepath.Glob(filepath.Join(emptyDir, "upper.cedana-prerestore-*")); len(backups) != 0 {
		t.Fatalf("empty upper left backups %v", backups)
	}
	if _, err := os.Stat(filepath.Join(emptyDir, "work")); err != nil {
		t.Fatalf("work dir not created: %v", err)
	}

	// A checkpoint with no rw-layer manifest fails and leaves the user's upper as it was.
	if err := os.RemoveAll(filepath.Join(ovDir, "upper")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backups[0], filepath.Join(ovDir, "upper")); err != nil {
		t.Fatal(err)
	}
	spec.HostDir = ovDir
	if _, err := restoreOverlayIntoHostDir(ctx, afero.NewMemMapFs(), spec); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("missing manifest: err=%v, want FailedPrecondition", err)
	}
	if b, err := os.ReadFile(filepath.Join(ovDir, "upper", "state.txt")); err != nil || string(b) != "tick=42" {
		t.Fatalf("upper after failed restore=%q err=%v, want the original tick=42", b, err)
	}
	if backups, _ := filepath.Glob(filepath.Join(ovDir, "upper.cedana-prerestore-*")); len(backups) != 0 {
		t.Fatalf("failed restore left backups %v", backups)
	}

	// The rollback that the caller runs after a later failure puts the original back too.
	rollback, err := restoreOverlayIntoHostDir(ctx, dumpFs, spec)
	if err != nil {
		t.Fatal(err)
	}
	rollback()
	if b, err := os.ReadFile(filepath.Join(ovDir, "upper", "state.txt")); err != nil || string(b) != "tick=42" {
		t.Fatalf("upper after rollback=%q err=%v, want the original tick=42", b, err)
	}

	// A relative or missing host dir is refused.
	for _, d := range []string{"", "rel/dir", filepath.Join(t.TempDir(), "gone")} {
		spec.HostDir = d
		if _, err := restoreOverlayIntoHostDir(ctx, dumpFs, spec); status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("host_dir=%q: err=%v, want FailedPrecondition", d, err)
		}
	}
}

// slurm.apptainer=false turns the integration off: an ordinary (non-Apptainer) job still
// takes the plain path, while an Apptainer container (starter or cedana-nsenter ancestry)
// fails closed with FailedPrecondition rather than falling through to host-namespace CRIU.
// An Apptainer checkpoint is also refused at restore rather than launching its holder.
func TestApptainerDisabledByConfig(t *testing.T) {
	origProc, origRec := procRoot, recordDir
	defer func() { procRoot, recordDir = origProc, origRec }()
	procRoot = t.TempDir()
	recordDir = t.TempDir()
	uid := uint32(os.Getuid())
	setupTrustedApptainerConfig(t, false, uid)
	// Non-Apptainer job passes through to next().
	setupFakeProc(t, procRoot, 400, 1, "bash", uid)
	setupFakeProc(t, procRoot, 401, 400, "python3", uid)
	var plainNext bool
	dump := PrepareApptainerForDump(func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (func() <-chan int, error) {
		plainNext = true
		return nil, nil
	})
	plainReq := &daemon.DumpReq{Details: &daemon.Details{Slurm: &slurmpb.Slurm{JobID: 699, PID: 401}}}
	if _, err := dump(context.Background(), types.Opts{DumpFs: afero.NewMemMapFs()}, &daemon.DumpResp{}, plainReq); err != nil || !plainNext {
		t.Fatalf("disabled non-Apptainer dump: err=%v next=%v, want plain path", err, plainNext)
	}

	// Apptainer job with launch record fails closed when opted out (never falls through).
	setupFakeProc(t, procRoot, 500, 1, "bash", uid)
	setupFakeProc(t, procRoot, 501, 500, "starter-suid", uid)
	setupFakeProc(t, procRoot, 502, 501, "python3", uid)
	raw, _ := json.Marshal(launchRecord{
		Version: 1, JobID: "700", StarterPID: 501, Binary: "/usr/bin/apptainer", Subcommand: "exec", ImagePath: "/x.sif",
	})
	if err := os.WriteFile(filepath.Join(recordDir, "cedana-apptainer-700-501.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var dumpNext bool
	dump2 := PrepareApptainerForDump(func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (func() <-chan int, error) {
		dumpNext = true
		return nil, nil
	})
	dumpReq := &daemon.DumpReq{Details: &daemon.Details{Slurm: &slurmpb.Slurm{JobID: 700, PID: 502}}}
	if _, err := dump2(context.Background(), types.Opts{DumpFs: afero.NewMemMapFs()}, &daemon.DumpResp{}, dumpReq); status.Code(err) != codes.FailedPrecondition || dumpNext {
		t.Fatalf("disabled Apptainer dump: err=%v next=%v, want FailedPrecondition without fallback", err, dumpNext)
	}

	dumpFs := afero.NewMemMapFs()
	if err := saveSpecToDump(dumpFs, &containerSpec{Version: 1, CriuMode: criuModeChrootFallback, Subcommand: "exec", ImagePath: "/x.sif"}); err != nil {
		t.Fatal(err)
	}
	var restoreNext bool
	restore := StartHolderForRestore(func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (func() <-chan int, error) {
		restoreNext = true
		return nil, nil
	})
	restoreReq := &daemon.RestoreReq{Details: &daemon.Details{Slurm: &slurmpb.Slurm{JobID: 700}}}
	if _, err := restore(context.Background(), types.Opts{DumpFs: dumpFs}, &daemon.RestoreResp{}, restoreReq); status.Code(err) != codes.FailedPrecondition || restoreNext {
		t.Fatalf("disabled restore of an Apptainer checkpoint: err=%v next=%v, want FailedPrecondition", err, restoreNext)
	}
}

// T5 (engine half): bundle.stamp integrity, host-root criu_mode refusal, and indeterminate
// cedana-nsenter ancestry fail closed before overlay/holder side effects.
func TestWave1BundleStampCriuModeAndIndeterminateLookup(t *testing.T) {
	origProc, origRec, origNs := procRoot, recordDir, nsenterPath
	defer func() { procRoot, recordDir, nsenterPath = origProc, origRec, origNs }()

	procRoot = t.TempDir()
	recordDir = t.TempDir()
	nsenterPath = filepath.Join(t.TempDir(), "cedana-slurm-task")
	if err := os.WriteFile(nsenterPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Getuid())
	setupTrustedApptainerConfig(t, true, uid)

	// 1. Indeterminate cedana-nsenter ancestry with no matching holder record fails closed.
	setupFakeProc(t, procRoot, 800, 1, "cedana", uid)
	setupFakeProc(t, procRoot, 801, 800, "cedana-nsenter", uid)
	setupFakeProc(t, procRoot, 802, 801, "python3", uid)
	if _, _, _, err := lookupLaunchForPayload(802, 777); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("indeterminate cedana-nsenter ancestry: err=%v, want FailedPrecondition", err)
	}

	// 2. Missing or tampered bundle.stamp fails dump before touching overlay or calling next().
	bdir := setupFakeCriuBundle(t, filepath.Join(t.TempDir(), "criu-bundle"), uid)
	if err := os.WriteFile(filepath.Join(bdir, "lib", "libcedana-root.so"), []byte("tampered-different-length"), 0o755); err != nil {
		t.Fatal(err)
	}
	setupFakeProc(t, procRoot, 500, 1, "bash", uid)
	setupFakeProc(t, procRoot, 501, 500, "starter-suid", uid)
	setupFakeProc(t, procRoot, 502, 501, "python3", uid)
	raw, _ := json.Marshal(launchRecord{
		Version: 1, JobID: "701", StarterPID: 501, Binary: "/usr/bin/apptainer", Subcommand: "exec", ImagePath: "/nonexistent.sif",
	})
	if err := os.WriteFile(filepath.Join(recordDir, "cedana-apptainer-701-501.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var called bool
	dump := PrepareApptainerForDump(func(context.Context, types.Opts, *daemon.DumpResp, *daemon.DumpReq) (func() <-chan int, error) {
		called = true
		return nil, nil
	})
	_, err := dump(context.Background(), types.Opts{DumpFs: afero.NewMemMapFs()}, &daemon.DumpResp{}, &daemon.DumpReq{
		Details: &daemon.Details{Slurm: &slurmpb.Slurm{JobID: 701, PID: 502}},
	})
	if status.Code(err) != codes.FailedPrecondition || called || !strings.Contains(err.Error(), "bundle") {
		t.Fatalf("tampered bundle dump: err=%v called=%v, want FailedPrecondition mentioning bundle", err, called)
	}

	// 3. Tampered bundle.stamp fails restore before staging overlay or starting holder.
	ovDir := filepath.Join(t.TempDir(), "ovl")
	if err := os.MkdirAll(filepath.Join(ovDir, "upper"), 0o755); err != nil {
		t.Fatal(err)
	}
	dumpFs := afero.NewMemMapFs()
	if err := saveSpecToDump(dumpFs, &containerSpec{
		Version: 1, CriuMode: criuModeChrootFallback, Subcommand: "exec", ImagePath: "/x.sif",
		Overlay: &overlaySpec{Mode: overlayWritableDir, HostDir: ovDir},
	}); err != nil {
		t.Fatal(err)
	}
	restore := StartHolderForRestore(func(context.Context, types.Opts, *daemon.RestoreResp, *daemon.RestoreReq) (func() <-chan int, error) {
		t.Fatal("next must not be called when bundle.stamp fails")
		return nil, nil
	})
	if _, err := restore(context.Background(), types.Opts{DumpFs: dumpFs}, &daemon.RestoreResp{}, &daemon.RestoreReq{
		Details: &daemon.Details{Slurm: &slurmpb.Slurm{JobID: 701}},
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("tampered bundle restore: err=%v, want FailedPrecondition", err)
	}

	// 4. Restore refuses criu_mode: "host-root" even with valid bundle.stamp, before side effects.
	setupFakeCriuBundle(t, filepath.Join(t.TempDir(), "criu-bundle-ok"), uid)
	hostRootFs := afero.NewMemMapFs()
	if err := saveSpecToDump(hostRootFs, &containerSpec{
		Version: 1, CriuMode: criuModeHostRoot, Subcommand: "exec", ImagePath: "/x.sif",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := restore(context.Background(), types.Opts{DumpFs: hostRootFs}, &daemon.RestoreResp{}, &daemon.RestoreReq{
		Details: &daemon.Details{Slurm: &slurmpb.Slurm{JobID: 702}},
	}); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), criuModeHostRoot) {
		t.Fatalf("host-root checkpoint restore: err=%v, want FailedPrecondition mentioning host-root", err)
	}
}

// A restored upper layer can hold read-only directories with entries. The rollback of a
// failed in-place restore and the stage-dir cleanup still remove it, so the user's original
// upper/ comes back.
func TestRollbackRemovesReadOnlyRestoredDirs(t *testing.T) {
	ctx := context.Background()
	srcUpper := t.TempDir()
	ro := filepath.Join(srcUpper, "cache")
	if err := os.MkdirAll(filepath.Join(ro, "mod"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ro, "mod", "go.mod"), []byte("module x\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{filepath.Join(ro, "mod"), ro} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = removeRestoredTree(srcUpper) })
	dumpFs := afero.NewMemMapFs()
	if _, err := overlay.DumpUpperDir(ctx, dumpFs, srcUpper, overlay.DumpOpts{}); err != nil {
		t.Fatal(err)
	}

	ovDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(ovDir, "upper"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ovDir, "upper", "state.txt"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = removeRestoredTree(ovDir) })
	rollback, err := restoreOverlayIntoHostDir(ctx, dumpFs, &overlaySpec{Mode: overlayWritableDir, Backend: "fuse-overlayfs", HostDir: ovDir})
	if err != nil {
		t.Fatalf("restoreOverlayIntoHostDir: %v", err)
	}
	if info, err := os.Stat(filepath.Join(ovDir, "upper", "cache")); err != nil || info.Mode().Perm() != 0o555 {
		t.Fatalf("restored read-only dir: info=%v err=%v", info, err)
	}
	rollback()
	if b, err := os.ReadFile(filepath.Join(ovDir, "upper", "state.txt")); err != nil || string(b) != "original" {
		t.Fatalf("upper after rollback=%q err=%v, want the original", b, err)
	}
	if backups, _ := filepath.Glob(filepath.Join(ovDir, "upper.cedana-prerestore-*")); len(backups) != 0 {
		t.Fatalf("rollback left the original stranded at %v", backups)
	}

	// A 0000 directory, which os.RemoveAll cannot even read without CAP_DAC_OVERRIDE.
	tree := t.TempDir()
	locked := filepath.Join(tree, "stage", "locked")
	if err := os.MkdirAll(filepath.Join(locked, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	if err := removeRestoredTree(filepath.Join(tree, "stage")); err != nil {
		t.Fatalf("removeRestoredTree: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(tree, "stage")); !os.IsNotExist(err) {
		t.Fatalf("stage dir still there: %v", err)
	}
}

func TestPrepareApptainerForDumpSkipsFreezeNilDumpFs(t *testing.T) {
	origProc, origRec := procRoot, recordDir
	defer func() { procRoot, recordDir = origProc, origRec }()
	procRoot = t.TempDir()
	recordDir = t.TempDir()

	uid := uint32(os.Getuid())
	setupTrustedApptainerConfig(t, true, uid)
	setupFakeProc(t, procRoot, 500, 1, "bash", uid)
	setupFakeProc(t, procRoot, 501, 500, "starter-suid", uid)
	setupFakeProc(t, procRoot, 502, 501, "python3", uid)
	raw, _ := json.Marshal(launchRecord{
		Version: 1, JobID: "901", StarterPID: 501, Binary: "/usr/bin/apptainer", Subcommand: "exec", ImagePath: "/x.sif",
	})
	if err := os.WriteFile(filepath.Join(recordDir, "cedana-apptainer-901-501.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	called := false
	gotGPUKey := false
	mw := PrepareApptainerForDump(func(ctx context.Context, _ types.Opts, _ *daemon.DumpResp, _ *daemon.DumpReq) (func() <-chan int, error) {
		called = true
		gotGPUKey, _ = ctx.Value(keys.GPU_ATTACHED_ANCESTOR_CONTEXT_KEY).(bool)
		return nil, nil
	})
	if _, err := mw(context.Background(), types.Opts{DumpFs: nil}, &daemon.DumpResp{}, &daemon.DumpReq{
		Details: &daemon.Details{Slurm: &slurmpb.Slurm{JobID: 901, PID: 502}},
	}); err != nil || !called || !gotGPUKey {
		t.Fatalf("Freeze/Unfreeze with nil DumpFs: err=%v called=%v gotGPUKey=%v, want pass-through with GPU ancestor key", err, called, gotGPUKey)
	}

	// Missing launch record on a recognized Apptainer payload (e.g. /tmp cleaned between
	// Freeze and Unfreeze): must still pass through with GPU ancestor key enabled so
	// Unfreeze does not leave the outer GPU controller frozen.
	if err := os.Remove(filepath.Join(recordDir, "cedana-apptainer-901-501.json")); err != nil {
		t.Fatal(err)
	}
	called, gotGPUKey = false, false
	if _, err := mw(context.Background(), types.Opts{DumpFs: nil}, &daemon.DumpResp{}, &daemon.DumpReq{
		Details: &daemon.Details{Slurm: &slurmpb.Slurm{JobID: 901, PID: 502}},
	}); err != nil || !called || !gotGPUKey {
		t.Fatalf("Freeze/Unfreeze with missing launch record: err=%v called=%v gotGPUKey=%v, want pass-through with GPU ancestor key", err, called, gotGPUKey)
	}

	// Plain non-Apptainer process: pass through without setting GPU ancestor key.
	called, gotGPUKey = false, false
	if _, err := mw(context.Background(), types.Opts{DumpFs: nil}, &daemon.DumpResp{}, &daemon.DumpReq{
		Details: &daemon.Details{Slurm: &slurmpb.Slurm{JobID: 901, PID: 500}},
	}); err != nil || !called || gotGPUKey {
		t.Fatalf("Freeze/Unfreeze for non-Apptainer process: err=%v called=%v gotGPUKey=%v, want pass-through without GPU ancestor key", err, called, gotGPUKey)
	}
}

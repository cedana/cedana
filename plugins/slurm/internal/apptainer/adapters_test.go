package apptainer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	slurmpb "buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/slurm"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/overlay"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/plugins/slurm/pkg/keys"
	"github.com/opencontainers/runc/libcontainer/configs"
	"github.com/spf13/afero"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestPrepareApptainerForDumpStopAndResumeCoordination(t *testing.T) {
	origProc, origRec, origNs, origSig, origWait := procRoot, recordDir, nsenterPath, signalProcessFn, starterWaitMax
	defer func() {
		procRoot, recordDir, nsenterPath, signalProcessFn, starterWaitMax = origProc, origRec, origNs, origSig, origWait
	}()

	procRoot = t.TempDir()
	recordDir = t.TempDir()
	starterWaitMax = 50 * time.Millisecond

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
	rec := LaunchRecord{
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

	dumpFs := afero.NewMemMapFs()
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

	var sawMntHandled bool
	var sawNsMap map[configs.NamespaceType]bool
	handler := PrepareApptainerForDump(func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (func() <-chan int, error) {
		sawMntHandled, _ = ctx.Value(keys.MNTNS_HANDLED_CONTEXT_KEY).(bool)
		sawNsMap, _ = ctx.Value(keys.APPTAINER_NS_HANDLED_CONTEXT_KEY).(map[configs.NamespaceType]bool)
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
	if !sawMntHandled || !sawNsMap[configs.NEWNS] {
		t.Fatalf("context keys not set: mnt=%v map=%v", sawMntHandled, sawNsMap)
	}
	wantSigs := []sigRec{{500, syscall.SIGSTOP}, {500, syscall.SIGKILL}}
	if !slices.Equal(gotSigs, wantSigs) {
		t.Fatalf("signals on success=%+v want %+v", gotSigs, wantSigs)
	}
	spec, err := LoadSpecFromDump(dumpFs)
	if err != nil || spec == nil || spec.ImagePath != sif {
		t.Fatalf("saved spec=%+v err=%v", spec, err)
	}

	// Case B: stop-dump fails -> SIGSTOP shell, then SIGCONT shell!
	setupFakeProc(t, procRoot, 501, 500, "starter-suid", uid)
	gotSigs = nil
	cb2 := &criu_client.NotifyCallbackMulti{}
	opts.CRIUCallback = cb2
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
	got := RewriteHolderOverlayArgs([]string{"--bind", "/scratch", "--writable-tmpfs", "--contain"}, &OverlaySpec{Mode: OverlayWritableTmpfs}, "/dev/shm/.cedana-ovl-1-abc")
	want := []string{"--bind", "/scratch", "--contain", "--overlay", "/dev/shm/.cedana-ovl-1-abc"}
	if !slices.Equal(got, want) {
		t.Fatalf("writable-tmpfs rewrite=%v want %v", got, want)
	}

	// Writable dir rewrite preserves :ro overlays and replaces only writable dir.
	got = RewriteHolderOverlayArgs(
		[]string{"--overlay", "/ro/layer.img:ro", "--overlay", "/orig/dir"},
		&OverlaySpec{Mode: OverlayWritableDir, OriginalArgIndex: 2},
		"/dev/shm/.cedana-ovl-1-def",
	)
	want = []string{"--overlay", "/ro/layer.img:ro", "--overlay", "/dev/shm/.cedana-ovl-1-def"}
	if !slices.Equal(got, want) {
		t.Fatalf("writable-dir rewrite=%v want %v", got, want)
	}

	// StageOverlayForRestore round-trip from dumped upperdir.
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

	t.Setenv(OverlayStageDirEnv, t.TempDir())
	stageDir, err := StageOverlayForRestore(ctx, dumpFs, &OverlaySpec{Mode: OverlayWritableTmpfs, UpperBytes: written}, 42)
	if err != nil {
		t.Fatalf("StageOverlayForRestore: %v", err)
	}
	defer os.RemoveAll(stageDir)

	data, err := os.ReadFile(filepath.Join(stageDir, "upper", "note.txt"))
	if err != nil || string(data) != "restored-from-rw-layer" {
		t.Fatalf("staged file=%q err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(stageDir, "work")); err != nil {
		t.Fatalf("missing work dir in stage: %v", err)
	}

	// Missing rw-layer.manifest must fail StageOverlayForRestore rather than returning an empty upperdir.
	stageParent := t.TempDir()
	t.Setenv(OverlayStageDirEnv, stageParent)
	emptyDumpFs := afero.NewMemMapFs()
	badStage, err := StageOverlayForRestore(ctx, emptyDumpFs, &OverlaySpec{Mode: OverlayWritableTmpfs, UpperBytes: 64}, 99)
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition for missing rw-layer.manifest, got stage=%q err=%v", badStage, err)
	}
	entries, rerr := os.ReadDir(stageParent)
	if rerr != nil || len(entries) != 0 {
		t.Fatalf("expected failed stage directory to be cleaned up, entries=%v err=%v", entries, rerr)
	}
}

func TestStartHolderForRestoreLifecycle(t *testing.T) {
	origNs, origBundle, origRec := nsenterPath, criuBundleDir, recordDir
	defer func() {
		nsenterPath, criuBundleDir, recordDir = origNs, origBundle, origRec
	}()

	tmp := t.TempDir()
	recordDir = tmp
	nsenterPath = filepath.Join(tmp, "cedana-nsenter")
	if err := os.WriteFile(nsenterPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	criuBundleDir = filepath.Join(tmp, "bundle")
	if err := os.MkdirAll(criuBundleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(criuBundleDir, "holder-pause"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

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
	spec := &ContainerSpec{
		Version:       1,
		Binary:        fakeApptainer,
		Subcommand:    "exec",
		ContainerArgs: []string{"--bind", "/scratch"},
		ImagePath:     sif,
		WorkDir:       tmp,
	}
	if err := SaveSpecToDump(dumpFs, spec); err != nil {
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
		return func() <-chan int { return payloadExit }, nil
	})

	codeFn, err := handler(context.Background(), opts, &daemon.RestoreResp{}, req)
	if err != nil {
		t.Fatalf("StartHolderForRestore: %v", err)
	}
	if holderPID == 0 {
		t.Fatal("expected non-zero holderPID")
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

	rec := LaunchRecord{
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

	gotRec, starterPID, shellPID, err := LookupLaunchForPayload(903, 1234)
	if err != nil {
		t.Fatalf("LookupLaunchForPayload restored sibling: %v", err)
	}
	if gotRec == nil || starterPID != 901 || shellPID != 0 || gotRec.ImagePath != "/data/app.sif" {
		t.Fatalf("unexpected lookup result: rec=%+v starter=%d shell=%d", gotRec, starterPID, shellPID)
	}
}

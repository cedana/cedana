package tpu

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/config"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/keys"
	"github.com/cedana/cedana/pkg/pjrt"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/types"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type fakeHost struct {
	events []string
	script string // what the fake worker runs
	found  int    // what Find gives
	alive  bool
	attach string   // the reply to `attach`
	mounts []string // the host directories mounted for the worker
}

func (f *fakeHost) Start(pid uint32, cmd *exec.Cmd) error {
	f.events = append(f.events, "spawn "+strings.Join(cmd.Args[1:], " "))
	cmd.Path, cmd.Args = "/bin/sh", []string{"sh", "-c", f.script}
	cmd.Env = append(cmd.Env, "PATH=/usr/bin:/bin")
	return cmd.Start()
}
func (f *fakeHost) Mount(_ uint32, dir, _ string) (func() error, error) {
	f.mounts = append(f.mounts, dir)
	return func() error { return nil }, nil
}
func (f *fakeHost) Checkpoint(_ context.Context, _ uint32, dir, mode string) (string, error) {
	f.events, f.alive = append(f.events, "checkpoint "+dir+" "+mode), mode == MODE_DETACH
	return "ok freeze 0.001s drain 0.000s dump 0.010s", nil
}
func (f *fakeHost) Attach(context.Context, uint32) (string, error) {
	f.events = append(f.events, "attach")
	return f.attach, nil
}
func (f *fakeHost) Find(uint32) (int, error) { return f.found, nil }
func (f *fakeHost) Environ(uint32) ([]string, error) {
	return []string{"CEDANA_PJRT_SOCKET=" + pjrt.SOCKET_PATH}, nil
}
func (f *fakeHost) Alive(int) bool     { return f.alive }
func (f *fakeHost) Frozen(uint32) bool { return false }

type tpuInstalled struct{ plugins.Manager }

func (tpuInstalled) IsInstalled(string) bool { return true }

func testOpts() types.Opts {
	return types.Opts{Plugins: tpuInstalled{}, CRIUCallback: &criu_client.NotifyCallbackMulti{}}
}

// sleeper starts a process in its own session that the test owns
func sleeper(t *testing.T) *exec.Cmd {
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })
	return cmd
}

func newWorkers(t *testing.T, host *fakeHost) *Workers {
	w := &Workers{host: host, logDir: t.TempDir(), own: map[uint32]*worker{}}
	t.Cleanup(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, wk := range w.own {
			unix.Kill(-wk.pid, unix.SIGKILL)
		}
	})
	return w
}

func restoreSetup(t *testing.T, script string, pid uint32) (*fakeHost, types.Restore, *daemon.RestoreReq) {
	images := t.TempDir()
	os.WriteFile(filepath.Join(images, "meta.bin"), []byte("meta"), 0o600)
	return restoreSetupIn(t, images, script, pid)
}

func restoreSetupIn(t *testing.T, images, script string, pid uint32) (*fakeHost, types.Restore, *daemon.RestoreReq) {
	host := &fakeHost{script: script}
	workers := newWorkers(t, host)
	criu := func(ctx context.Context, _ types.Opts, resp *daemon.RestoreResp, _ *daemon.RestoreReq) (func() <-chan int, error) {
		host.events = append(host.events, "criu")
		resp.PID = pid
		*ctx.Value(keys.TPU_CONTAINER_ENV_CONTEXT_KEY).(*[]string) = []string{"CEDANA_PJRT_REAL=/lib/libtpu.so"}
		return nil, nil
	}
	req := &daemon.RestoreReq{Criu: &criu_proto.CriuOpts{ImagesDir: proto.String(images)}}
	return host, Restore(workers)(criu), req
}

func TestRestoreSpawnsAfterCRIU(t *testing.T) {
	line := "cedana-pjrt-worker: restore /run/cedana-pjrt/images: client 0.100s, total 0.120s"
	job := sleeper(t)
	host, restore, req := restoreSetup(t, "echo '"+line+"' >&2; sleep 30", uint32(job.Process.Pid))
	resp := &daemon.RestoreResp{State: &daemon.ProcessState{TPUEnabled: true}}
	if _, err := restore(context.Background(), testOpts(), resp, req); err != nil {
		t.Fatalf("restore: %v", err)
	}
	want := []string{"criu", "spawn --socket " + pjrt.SOCKET_PATH + " --real /lib/libtpu.so --restore " + pjrt.IMAGES_MOUNT}
	if !slices.Equal(host.events, want) {
		t.Fatalf("events %q, want %q", host.events, want)
	}
}

// The TPU state is at the top of the images directory, which remote storage keeps whole
func TestRestoreMountsTheImagesDirectory(t *testing.T) {
	line := "cedana-pjrt-worker: restore /run/cedana-pjrt/images: client 0.100s, total 0.120s"
	job := sleeper(t)
	host, restore, req := restoreSetup(t, "echo '"+line+"' >&2; sleep 30", uint32(job.Process.Pid))
	resp := &daemon.RestoreResp{State: &daemon.ProcessState{TPUEnabled: true}}
	if _, err := restore(context.Background(), testOpts(), resp, req); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if want := []string{req.GetCriu().GetImagesDir()}; !slices.Equal(host.mounts, want) {
		t.Fatalf("mounts %q, want %q", host.mounts, want)
	}
}

// A checkpoint of an older build has its TPU state in the tpu subdirectory
func TestRestoreReadsTheLegacySubdirectory(t *testing.T) {
	images := t.TempDir()
	legacy := filepath.Join(images, pjrt.IMAGES_SUBDIR)
	os.MkdirAll(legacy, 0o700)
	os.WriteFile(filepath.Join(legacy, "meta.bin"), []byte("meta"), 0o600)
	line := "cedana-pjrt-worker: restore /run/cedana-pjrt/images: client 0.100s, total 0.120s"
	job := sleeper(t)
	host, restore, req := restoreSetupIn(t, images, "echo '"+line+"' >&2; sleep 30", uint32(job.Process.Pid))
	resp := &daemon.RestoreResp{State: &daemon.ProcessState{TPUEnabled: true}}
	if _, err := restore(context.Background(), testOpts(), resp, req); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if want := []string{legacy}; !slices.Equal(host.mounts, want) {
		t.Fatalf("mounts %q, want %q", host.mounts, want)
	}
}

func TestRestoreWorkerExit3KillsJob(t *testing.T) {
	job := sleeper(t)
	_, restore, req := restoreSetup(t, "exit 3", uint32(job.Process.Pid))
	resp := &daemon.RestoreResp{State: &daemon.ProcessState{TPUEnabled: true}}
	if _, err := restore(context.Background(), testOpts(), resp, req); status.Code(err) != codes.Internal {
		t.Fatalf("restore error %v, want Internal", err)
	}
	if err := job.Wait(); err == nil || !strings.Contains(err.Error(), "killed") {
		t.Fatalf("job: %v, want killed", err)
	}
}

func dumpSetup(t *testing.T, host *fakeHost, leaveRunning bool) (types.Dump, *exec.Cmd, *daemon.DumpResp, *daemon.DumpReq) {
	job := sleeper(t)
	criu := func(context.Context, types.Opts, *daemon.DumpResp, *daemon.DumpReq) (func() <-chan int, error) {
		host.events = append(host.events, "criu")
		return nil, nil
	}
	resp := &daemon.DumpResp{State: &daemon.ProcessState{PID: uint32(job.Process.Pid)}}
	req := &daemon.DumpReq{Criu: &criu_proto.CriuOpts{ImagesDir: proto.String(t.TempDir()), LeaveRunning: proto.Bool(leaveRunning)}}
	return Dump(newWorkers(t, host))(criu), job, resp, req
}

func TestDumpCheckpointsBeforeCRIU(t *testing.T) {
	host := &fakeHost{alive: true, found: sleeper(t).Process.Pid}
	dump, _, resp, req := dumpSetup(t, host, false)
	if _, err := dump(context.Background(), testOpts(), resp, req); err != nil {
		t.Fatalf("dump: %v", err)
	}
	if want := []string{"checkpoint " + pjrt.IMAGES_MOUNT + " exit", "criu"}; !slices.Equal(host.events, want) {
		t.Fatalf("events %q, want %q", host.events, want)
	}
	// The TPU state goes to the top of the images directory: CSX keeps no subdirectory
	if want := []string{req.GetCriu().GetImagesDir()}; !slices.Equal(host.mounts, want) {
		t.Fatalf("mounts %q, want %q", host.mounts, want)
	}
	if !resp.State.TPUEnabled {
		t.Fatalf("TPUEnabled not set in the dumped state")
	}
}

func TestDumpLeaveRunningDetachesAndAttaches(t *testing.T) {
	host := &fakeHost{alive: true, found: sleeper(t).Process.Pid, attach: "ok"}
	dump, _, resp, req := dumpSetup(t, host, true)
	if _, err := dump(context.Background(), testOpts(), resp, req); err != nil {
		t.Fatalf("dump: %v", err)
	}
	if want := []string{"checkpoint " + pjrt.IMAGES_MOUNT + " detach", "criu", "attach"}; !slices.Equal(host.events, want) {
		t.Fatalf("events %q, want %q", host.events, want)
	}
}

func TestDumpAttachFailureKillsJobAndWorker(t *testing.T) {
	worker := sleeper(t)
	host := &fakeHost{alive: true, found: worker.Process.Pid, attach: "error listen: Address in use"}
	dump, job, resp, req := dumpSetup(t, host, true)
	if _, err := dump(context.Background(), testOpts(), resp, req); status.Code(err) != codes.Internal {
		t.Fatalf("dump error %v, want Internal", err)
	}
	for name, cmd := range map[string]*exec.Cmd{"job": job, "worker": worker} {
		if err := cmd.Wait(); err == nil || !strings.Contains(err.Error(), "killed") {
			t.Fatalf("%s: %v, want killed", name, err)
		}
	}
}

func TestDumpRefusesStreams(t *testing.T) {
	saved := config.Global.Checkpoint.Streams
	t.Cleanup(func() { config.Global.Checkpoint.Streams = saved })
	for _, c := range []struct {
		name      string
		req, conf int32
	}{{"request", 4, 0}, {"config", 0, 4}} {
		t.Run(c.name, func(t *testing.T) {
			config.Global.Checkpoint.Streams = c.conf
			host := &fakeHost{alive: true, found: sleeper(t).Process.Pid}
			dump, _, resp, req := dumpSetup(t, host, false)
			req.Streams = c.req
			if _, err := dump(context.Background(), testOpts(), resp, req); status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("dump error %v, want FailedPrecondition", err)
			}
			if len(host.events) != 0 {
				t.Fatalf("events %q, want none", host.events)
			}
		})
	}
}

func TestHoldWithPtraceClearsFreezeCgroup(t *testing.T) {
	opts := &criu_proto.CriuOpts{FreezeCgroup: proto.String("/sys/fs/cgroup/pod/ctr")}
	if err := holdWithPtrace(1).InitializeDumpFunc(context.Background(), opts); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if opts.GetFreezeCgroup() != "" {
		t.Fatalf("FreezeCgroup still set: CRIU would freeze the TPU worker")
	}
}

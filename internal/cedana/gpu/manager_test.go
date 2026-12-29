package gpu

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"buf.build/gen/go/cedana/cedana-gpu/grpc/go/gpu/gpugrpc"
	"buf.build/gen/go/cedana/cedana-gpu/protocolbuffers/go/gpu"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/gofrs/flock"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc"
)

type syncer interface {
	Sync(ctx context.Context) error
}

func syncReturns(t *testing.T, s syncer, ctx context.Context) error {
	t.Helper()
	result := make(chan error, 1)
	go func() { result <- s.Sync(ctx) }()
	select {
	case err := <-result:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("Sync is still waiting for the running sync")
		return nil
	}
}

// A caller that finds a sync running stops waiting when its context ends. A running sync
// can wait on a controller's termination for a long time, and a dump must not wait with it.
func TestSyncWaiterStopsOnContext(t *testing.T) {
	simple := &ManagerSimple{}
	for name, s := range map[string]syncer{
		"ManagerSimple": simple,
		"ManagerPool":   &ManagerPool{ManagerSimple: &ManagerSimple{}},
	} {
		t.Run(name, func(t *testing.T) {
			var m *ManagerSimple
			switch v := s.(type) {
			case *ManagerSimple:
				m = v
			case *ManagerPool:
				m = v.ManagerSimple
			}

			done, err := m.waitOrStartSync(context.Background()) // the running sync
			if err != nil || done == nil {
				t.Fatalf("could not start a sync: %v", err)
			}
			defer done()

			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			if err := syncReturns(t, s, ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %v, want the context's error", err)
			}
		})
	}
}

// A caller that finds a sync running returns when that sync ends
func TestSyncWaiterReturnsWhenSyncEnds(t *testing.T) {
	m := &ManagerSimple{}
	done, err := m.waitOrStartSync(context.Background())
	if err != nil || done == nil {
		t.Fatalf("could not start a sync: %v", err)
	}

	result := make(chan error, 1)
	go func() { result <- m.Sync(context.Background()) }()

	select {
	case err := <-result:
		t.Fatalf("Sync returned %v before the running sync ended", err)
	case <-time.After(50 * time.Millisecond):
	}
	done()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Sync did not return after the running sync ended")
	}
}

// At most one caller runs the sync at a time, and every caller returns
func TestSyncRunsOneAtATime(t *testing.T) {
	m := &ManagerSimple{}
	var running, most atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			done, err := m.waitOrStartSync(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			if done == nil {
				return // waited for another caller's sync
			}
			n := running.Add(1)
			for {
				prev := most.Load()
				if n <= prev || most.CompareAndSwap(prev, n) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			running.Add(-1)
			done()
		})
	}
	wg.Wait()
	if most.Load() != 1 {
		t.Fatalf("%d syncs ran at once, want 1", most.Load())
	}
}

// A GPU plugin with no binary, so a spawn fails
type fakePlugins struct {
	plugins.Manager
	gets atomic.Int32
}

func (f *fakePlugins) Get(name string) *plugins.Plugin {
	f.gets.Add(1)
	return &plugins.Plugin{Binaries: []plugins.Binary{{Name: "nonexistent", InstallDir: "/nonexistent"}}}
}

// A pool manager with only the controllers a test stores
func newTestPoolManager(t *testing.T, poolSize int) (*ManagerPool, *fakePlugins) {
	t.Helper()
	gpuConfig := config.Global.GPU
	t.Cleanup(func() { config.Global.GPU = gpuConfig })
	config.Global.GPU.SockDir = t.TempDir()
	config.Global.GPU.LogDir = ""
	config.Global.GPU.Debug = false

	fake := &fakePlugins{}
	return &ManagerPool{ManagerSimple: &ManagerSimple{plugins: fake}, poolSize: poolSize}, fake
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	logger := log.Logger
	t.Cleanup(func() { log.Logger = logger })
	buf := &bytes.Buffer{}
	log.Logger = zerolog.New(buf).Level(zerolog.DebugLevel)
	return buf
}

func TestPoolSyncSkipsHeldController(t *testing.T) {
	m, fake := newTestPoolManager(t, 1)
	c := newStaleController(t, &m.controllers)

	c.Termination.Lock() // the dump
	if err := syncReturns(t, m, context.Background()); err != nil {
		t.Fatal(err)
	}

	if m.controllers.Get(c.ID) == nil {
		t.Fatal("the held controller is no longer in the pool")
	}
	if _, ok := m.held[c.ID]; !ok {
		t.Fatal("the held controller is not recorded as skipped")
	}
	booking := flock.New(c.Booking.Path())
	if locked, _ := booking.TryLock(); !locked {
		t.Fatal("the sync kept the booking lock of the held controller")
	}
	booking.Unlock()
	if fake.gets.Load() == 0 {
		t.Fatal("the sync did not go on to refill the pool")
	}

	c.Termination.Unlock() // FinalizeDump
	if err := syncReturns(t, m, context.Background()); err != nil {
		t.Fatal(err)
	}
	if m.controllers.Get(c.ID) != nil {
		t.Fatal("the sync did not terminate the controller once the lock was free")
	}
	if len(m.held) != 0 {
		t.Fatalf("%d controllers still recorded as skipped", len(m.held))
	}
}

// A daemon that stops ends its jobs, and their controllers with them, when its own context is over already
func TestDetachAfterShutdown(t *testing.T) {
	m, _ := newTestPoolManager(t, 0)
	c := newStaleController(t, &m.controllers)

	cmd := exec.Command("sh", "-c", "trap 'sleep 0.2; touch ended; exit' TERM; echo; while :; do sleep 0.05; done")
	cmd.Dir = t.TempDir()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	out.Read(make([]byte, 1)) // the trap is set
	c.PID, c.ParentPID = uint32(cmd.Process.Pid), uint32(os.Getpid())

	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.Detach(stopped, c.AttachedPID); err != nil {
		t.Fatal(err)
	}
	if m.controllers.Get(c.ID) != nil {
		t.Fatal("the controller is still in the pool")
	}
	if _, err := os.Stat(cmd.Dir + "/ended"); err != nil {
		t.Error("the controller was killed at once, without the time to end by itself")
	}
}

func TestPoolSyncWarnsOnceForHeldController(t *testing.T) {
	m, _ := newTestPoolManager(t, 0)
	c := newStaleController(t, &m.controllers)
	logs := captureLog(t)

	c.Termination.Lock()
	defer c.Termination.Unlock()

	const warning = "held by a dump or restore for more than 1 min"
	for i := range 7 {
		if err := syncReturns(t, m, context.Background()); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if strings.Contains(logs.String(), warning) {
				t.Fatal("warned on the first skip")
			}
			m.held[c.ID].since = time.Now().Add(-2 * HELD_WARN_AFTER)
		}
	}
	if n := strings.Count(logs.String(), warning); n != 1 {
		t.Fatalf("%d warnings for 7 syncs, want 1", n)
	}
	if n := strings.Count(logs.String(), "skipping stale GPU controller held by a dump or restore"); n != 7 {
		t.Fatalf("%d skips logged for 7 syncs, want 7", n)
	}
}

func TestPoolSyncLogsCapturedStderr(t *testing.T) {
	tests := []struct {
		name   string
		errBuf *bytes.Buffer
		want   int
	}{
		{"found on disk", nil, 0},
		{"spawned, no stderr", &bytes.Buffer{}, 0},
		{"spawned, with stderr", bytes.NewBufferString("cuda init failed"), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _ := newTestPoolManager(t, 0)
			c := newStaleController(t, &m.controllers)
			c.ErrBuf = tt.errBuf
			logs := captureLog(t)

			if err := syncReturns(t, m, context.Background()); err != nil {
				t.Fatal(err)
			}
			if m.controllers.Get(c.ID) != nil {
				t.Fatal("the sync did not terminate the stale controller")
			}
			if n := strings.Count(logs.String(), "stale GPU controller captured stderr"); n != tt.want {
				t.Fatalf("%d stderr logs, want %d", n, tt.want)
			}
			if strings.Contains(logs.String(), "<nil>") {
				t.Fatal("logged <nil>")
			}
			if tt.want > 0 && !strings.Contains(logs.String(), "cuda init failed") {
				t.Fatal("the stderr log does not carry the captured stderr")
			}
		})
	}
}

// An installed GPU plugin whose binary is not there
type installedGPU struct{ plugins.Manager }

func (installedGPU) Get(string) *plugins.Plugin {
	return &plugins.Plugin{Status: plugins.INSTALLED, Binaries: []plugins.Binary{{Name: "nonexistent", InstallDir: "/nonexistent"}}}
}

// A node without a GPU passes the GPU check: the helper installs the plugin on every node.
func TestChecksWithoutGPU(t *testing.T) {
	saved := NVIDIA_GPUS
	t.Cleanup(func() { NVIDIA_GPUS = saved })
	m := &ManagerSimple{plugins: installedGPU{}}

	NVIDIA_GPUS = t.TempDir()
	if c := m.Checks()[0](t.Context())[0]; len(c.Errors) > 0 || c.Data != "no NVIDIA GPU on this node" {
		t.Errorf("no GPU: %q %v", c.Data, c.Errors)
	}

	if err := os.Mkdir(filepath.Join(NVIDIA_GPUS, "0000:00:1e.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if c := m.Checks()[0](t.Context())[0]; len(c.Errors) == 0 {
		t.Errorf("a GPU node with no controller binary passed: %q", c.Data)
	}
}

// saysController answers as a controller does, with what it is told to say
type saysController struct {
	gpugrpc.UnimplementedControllerServer
	info *gpu.InfoResp
}

func (s saysController) Info(context.Context, *gpu.InfoReq) (*gpu.InfoResp, error) {
	return s.info, nil
}

func listenAsController(t *testing.T, id string, uid int, info *gpu.InfoResp) {
	t.Helper()
	path := fmt.Sprintf(CONTROLLER_SOCKET_FORMATTER, config.Global.GPU.SockDir, id)
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(path, uid, uid); err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	gpugrpc.RegisterControllerServer(server, saysController{info: info})
	go server.Serve(listener)
	t.Cleanup(server.Stop)
}

// Any user can answer on a socket among the controllers'. The PIDs it names must be that user's own: a stale
// controller is killed, and the process one is attached to is dumped through it.
func TestSyncTakesOnlyItsUsersPIDs(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	const user = 65534
	sleep := func(uid uint32) *exec.Cmd {
		cmd := exec.Command("sleep", "60")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Credential: &syscall.Credential{Uid: uid, Gid: uid}}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		return cmd
	}
	victim, own := sleep(0), sleep(user)

	m, _ := newTestPoolManager(t, 0)
	listenAsController(t, "kills", user, &gpu.InfoResp{PID: uint32(victim.Process.Pid), AttachedPID: 1 << 30})
	listenAsController(t, "takes", user, &gpu.InfoResp{PID: uint32(own.Process.Pid), AttachedPID: uint32(victim.Process.Pid)})
	for range MAX_SYNC_FAILURES + 1 {
		if err := m.Sync(t.Context()); err != nil {
			t.Fatal(err)
		}
		if m.IsAttached(uint32(victim.Process.Pid)) {
			t.Error("a user's controller is taken as attached to root's process")
		}
	}
	if !utils.PidRunning(uint32(victim.Process.Pid)) {
		t.Error("root's process was killed as a user's controller")
	}
}

// A controller that another process has terminated, as one with --no-server does its own, is not in the pool
// for good: its PID can be another job's by then, and a daemon that stops waits for the pool to be empty.
func TestPoolForgetsTerminatedElsewhere(t *testing.T) {
	m, _ := newTestPoolManager(t, 0)
	booking, err := newBooking(filepath.Join(t.TempDir(), "booking"))
	if err != nil {
		t.Fatal(err)
	}
	booking.Unlock()
	c := &controller{ID: "gone", Booking: booking, AttachedPID: 1 << 30, Terminated: make(chan int, 1)}
	m.controllers.Store(c.ID, c)
	os.Remove(booking.Path())

	if err := m.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if m.IsAttached(c.AttachedPID) || m.stale != 0 {
		t.Errorf("it is still in the pool (%d stale)", m.stale)
	}
}

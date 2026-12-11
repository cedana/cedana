package gpu

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/cedana/cedana/pkg/keys"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"buf.build/gen/go/cedana/cedana-gpu/grpc/go/gpu/gpugrpc"
	"buf.build/gen/go/cedana/cedana-gpu/protocolbuffers/go/gpu"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/gofrs/flock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
)

// A GPU controller client that answers Freeze and Unfreeze only
type fakeControllerClient struct {
	gpugrpc.ControllerClient
	freezeErr error
	freezes   atomic.Int32
	unfreezes atomic.Int32
}

func (f *fakeControllerClient) Freeze(ctx context.Context, in *gpu.FreezeReq, opts ...grpc.CallOption) (*gpu.FreezeResp, error) {
	f.freezes.Add(1)
	if f.freezeErr != nil {
		return nil, f.freezeErr
	}
	return &gpu.FreezeResp{}, nil
}

func (f *fakeControllerClient) Unfreeze(ctx context.Context, in *gpu.UnfreezeReq, opts ...grpc.CallOption) (*gpu.UnfreezeResp, error) {
	f.unfreezes.Add(1)
	return &gpu.UnfreezeResp{}, nil
}

// An Info that does not answer: it sends the deadline it was given, then returns only
// when its context ends
type silentInfoClient struct {
	gpugrpc.ControllerClient
	called chan infoDeadline
}

type infoDeadline struct {
	at  time.Time
	set bool
}

func (s *silentInfoClient) Info(ctx context.Context, in *gpu.InfoReq, opts ...grpc.CallOption) (*gpu.InfoResp, error) {
	at, set := ctx.Deadline()
	s.called <- infoDeadline{at, set}
	<-ctx.Done()
	return nil, ctx.Err()
}

// A controller that does not answer Info must not hold controller.Sync for ever: the pool
// sync calls it with contexts that have no deadline, and every dump waits on that sync.
func TestControllerSyncBoundsInfo(t *testing.T) {
	conn, err := grpc.NewClient("passthrough:///unused", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	client := &silentInfoClient{called: make(chan infoDeadline, 1)}
	c := &controller{
		ID:               "test-controller",
		Address:          "unix:///nonexistent.sock",
		Terminated:       make(chan int, 1),
		ClientConn:       conn,
		ControllerClient: client,
	}

	// A caller with no deadline, as the pool's background loop; it cancels only so the
	// test does not wait the full INFO_TIMEOUT
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	start := time.Now()
	go func() { result <- c.Sync(ctx, false) }()

	var got infoDeadline
	select {
	case got = <-client.called:
	case <-time.After(2 * time.Second):
		t.Fatal("Sync never called Info")
	}
	cancel()
	if err := <-result; err == nil {
		t.Fatal("Sync succeeded with a controller that does not answer")
	}
	if !got.set {
		t.Fatal("Info got a context with no deadline")
	}
	if d := got.at.Sub(start); d > INFO_TIMEOUT+time.Second || d < INFO_TIMEOUT-time.Second {
		t.Fatalf("Info deadline %v after the call, want about %v", d, INFO_TIMEOUT)
	}
}

func TestTerminateKillsControllerIgnoringSignal(t *testing.T) {
	cmd := exec.Command("sh", "-c", "trap '' TERM; sleep 60 & echo $!; wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var worker uint32
	if _, err := fmt.Fscan(out, &worker); err != nil {
		cmd.Process.Kill()
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })

	c := &controller{
		ID:         "test-unresponsive-controller",
		PID:        uint32(cmd.Process.Pid),
		ParentPID:  uint32(os.Getpid()),
		Booking:    flock.New(filepath.Join(t.TempDir(), "booking")),
		Terminated: make(chan int, 1),
	}
	p := &pool{}
	p.Store(c.ID, c)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		p.Terminate(ctx, c.ID)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Terminate still waiting for a controller that ignores its termination signal")
	}

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	<-utils.WaitForPidCtx(waitCtx, worker)
	if waitCtx.Err() != nil {
		t.Fatal("the controller's worker is still running")
	}
}

func newFakePool(t *testing.T, client *fakeControllerClient) (*pool, *controller) {
	t.Helper()
	c := &controller{
		ID:               "test-controller",
		Terminated:       make(chan int, 1),
		ControllerClient: client,
	}
	p := &pool{}
	p.Store(c.ID, c)
	return p, c
}

func dumpOpts() *criu_proto.CriuOpts {
	return &criu_proto.CriuOpts{Pid: proto.Int32(1), LeaveRunning: proto.Bool(false)}
}

// waitGoroutines waits for the goroutine count to drop back to at most n
func waitGoroutines(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > n {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines left, want at most %d", runtime.NumGoroutine(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A failed freeze must release the termination lock: CRIU calls no FinalizeDump after a
// failed InitializeDump, and a kept lock blocks the pool's sync and every later dump.
func TestInitializeDumpReleasesLockOnFailedFreeze(t *testing.T) {
	client := &fakeControllerClient{freezeErr: errors.New("Freeze failed for worker pid 89501")}
	p, c := newFakePool(t, client)
	callback := p.CRIUCallback(c.ID)

	before := runtime.NumGoroutine()
	err := callback.InitializeDumpFunc(context.Background(), dumpOpts())
	if err == nil {
		t.Fatal("InitializeDump succeeded with a failing freeze")
	}
	if !c.Termination.TryLock() {
		t.Fatal("the termination lock is still held after a failed freeze")
	}
	c.Termination.Unlock()

	// The freeze watcher ends with the call, though the controller never terminates
	waitGoroutines(t, before)
}

// A successful freeze keeps the lock for FinalizeDump. When the dump stops before the GPU
// dump, for example on a later callback, FinalizeDump unfreezes the process and unlocks.
func TestFinalizeDumpUnfreezesWhenGPUDumpNeverStarted(t *testing.T) {
	client := &fakeControllerClient{}
	p, c := newFakePool(t, client)
	callback := p.CRIUCallback(c.ID)

	before := runtime.NumGoroutine()
	if err := callback.InitializeDumpFunc(context.Background(), dumpOpts()); err != nil {
		t.Fatal(err)
	}
	if c.Termination.TryLock() {
		t.Fatal("the termination lock was released after a successful freeze")
	}
	if err := callback.FinalizeDumpFunc(context.Background(), dumpOpts(), errors.New("a later callback failed")); err != nil {
		t.Fatal(err)
	}
	if got := client.unfreezes.Load(); got != 1 {
		t.Fatalf("%d unfreezes, want 1", got)
	}
	if !c.Termination.TryLock() {
		t.Fatal("FinalizeDump did not release the termination lock")
	}
	c.Termination.Unlock()
	waitGoroutines(t, before)
}

// Without a successful freeze there is nothing to unfreeze
func TestFinalizeDumpDoesNotUnfreezeWithoutFreeze(t *testing.T) {
	client := &fakeControllerClient{freezeErr: errors.New("freeze failed")}
	p, c := newFakePool(t, client)
	callback := p.CRIUCallback(c.ID)

	if err := callback.InitializeDumpFunc(context.Background(), dumpOpts()); err == nil {
		t.Fatal("InitializeDump succeeded with a failing freeze")
	}
	// As NotifyCallbackMulti does for a callback that started before a later one failed
	c.Termination.Lock()
	if err := callback.FinalizeDumpFunc(context.Background(), dumpOpts(), errors.New("freeze failed")); err != nil {
		t.Fatal(err)
	}
	if got := client.unfreezes.Load(); got != 0 {
		t.Fatalf("%d unfreezes, want 0", got)
	}
}

// Terminates c as Terminate does, under its termination lock, while a callback waits for it
func terminateWhileWaiting(t *testing.T, c *controller, callback func() error) error {
	t.Helper()
	c.Termination.Lock()
	result := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				result <- fmt.Errorf("panicked: %v", r)
			}
		}()
		result <- callback()
	}()
	time.Sleep(50 * time.Millisecond) // the callback is now waiting for the lock
	c.Terminating.Store(true)
	c.ClientConn = nil
	c.ControllerClient = nil
	c.Termination.Unlock()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("callback did not return after the controller was terminated")
		return nil
	}
}

// A dump of a job whose GPU controller is being terminated (e.g. the job just exited) must
// fail, not use the terminated controller (nil client, which panicked and took down the daemon)
func TestInitializeDumpFailsOnTerminatedController(t *testing.T) {
	p, c := newFakePool(t, &fakeControllerClient{})
	callback := p.CRIUCallback(c.ID)

	err := terminateWhileWaiting(t, c, func() error {
		return callback.InitializeDumpFunc(context.Background(), dumpOpts())
	})
	if err == nil || strings.Contains(err.Error(), "panicked") {
		t.Fatalf("got %v, want an error for the terminated controller", err)
	}
	if !c.Termination.TryLock() {
		t.Fatal("the termination lock is still held")
	}
	c.Termination.Unlock()
}

func TestInitializeRestoreFailsOnTerminatedController(t *testing.T) {
	p, c := newFakePool(t, &fakeControllerClient{})
	callback := p.CRIUCallback(c.ID)

	err := terminateWhileWaiting(t, c, func() error {
		return callback.InitializeRestoreFunc(context.Background(), dumpOpts())
	})
	if err == nil || strings.Contains(err.Error(), "panicked") {
		t.Fatalf("got %v, want an error for the terminated controller", err)
	}
	if !c.Termination.TryLock() {
		t.Fatal("the termination lock is still held")
	}
	c.Termination.Unlock()
}

// A stale controller with no process
func newStaleController(t *testing.T, p *pool) *controller {
	t.Helper()
	c := &controller{
		ID:         "test-stale-controller",
		ErrBuf:     &bytes.Buffer{},
		Booking:    flock.New(filepath.Join(t.TempDir(), "booking")),
		Terminated: make(chan int, 1),
	}
	p.Store(c.ID, c)
	return c
}

func TestTryTerminateSkipsHeldController(t *testing.T) {
	p := &pool{}
	c := newStaleController(t, p)

	c.Termination.Lock()
	defer c.Termination.Unlock()

	result := make(chan bool, 1)
	go func() { result <- p.TryTerminate(context.Background(), c.ID) }()
	select {
	case terminated := <-result:
		if terminated {
			t.Fatal("TryTerminate terminated a held controller")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TryTerminate waited for the termination lock")
	}
	if p.Get(c.ID) == nil {
		t.Fatal("the held controller is no longer in the pool")
	}
	if c.Terminating.Load() {
		t.Fatal("the held controller is marked as terminating")
	}
}

func TestTryTerminateTerminatesFreeController(t *testing.T) {
	p := &pool{}
	c := newStaleController(t, p)

	if !p.TryTerminate(context.Background(), c.ID) {
		t.Fatal("TryTerminate skipped a controller nobody holds")
	}
	if p.Get(c.ID) != nil {
		t.Fatal("the terminated controller is still in the pool")
	}
	select {
	case <-c.Terminated:
	default:
		t.Fatal("Terminated is not closed")
	}
	if !p.TryTerminate(context.Background(), c.ID) {
		t.Fatal("TryTerminate of a controller no longer in the pool returned false")
	}
}

func TestPoolFindAncestor(t *testing.T) {
	m := &ManagerSimple{}
	p := &m.controllers
	shellCtrl := &controller{ID: "shell-gpu", AttachedPID: 100}
	directCtrl := &controller{ID: "direct-gpu", AttachedPID: 300}
	p.Store(shellCtrl.ID, shellCtrl)
	p.Store(directCtrl.ID, directCtrl)

	parents := map[uint32]uint32{
		200: 100, // launcher child under outer shell
		201: 200, // inner payload under launcher child
		300: 200, // direct match takes precedence over ancestor
		400: 401, // unrelated chain ending at PID 1
		401: 1,
		500: 501, // cycle guard
		501: 500,
	}
	orig := parentPIDFn
	parentPIDFn = func(pid uint32) (uint32, bool) {
		ppid, ok := parents[pid]
		return ppid, ok
	}
	t.Cleanup(func() { parentPIDFn = orig })

	if got := p.FindAncestor(100); got != shellCtrl {
		t.Fatalf("FindAncestor(100) = %v, want shell-gpu", got)
	}
	if got := p.FindAncestor(201); got != shellCtrl {
		t.Fatalf("FindAncestor(201) = %v, want shell-gpu via ancestor walk", got)
	}
	if got := p.FindAncestor(300); got != directCtrl {
		t.Fatalf("FindAncestor(300) = %v, want direct-gpu (exact match precedence)", got)
	}
	if got := p.FindAncestor(400); got != nil {
		t.Fatalf("FindAncestor(400) = %v, want nil", got)
	}
	if got := p.FindAncestor(500); got != nil {
		t.Fatalf("FindAncestor(500) = %v, want nil on cycle", got)
	}

	// Find, which Detach, IsAttached, GetID, Freeze and Unfreeze use for every runtime, is
	// exact: a child of a GPU-attached process does not get its parent's controller.
	if got := p.Find(201); got != nil {
		t.Fatalf("Find(201) = %v, want nil (exact lookup)", got)
	}
	if m.IsAttached(201) || m.GetID(201) != "" {
		t.Fatal("ManagerSimple reports a child of a GPU-attached process as attached")
	}
	if err := m.Detach(context.Background(), 201); err == nil {
		t.Fatal("Detach of a child terminated its parent's controller")
	}
	if got, ok := m.AttachedAncestor(201); !ok || got != 100 {
		t.Fatalf("AttachedAncestor(201) = %d, %v, want 100", got, ok)
	}
	if got := controllerPID(context.Background(), m, 201); got != 201 {
		t.Fatalf("controllerPID without the context key = %d, want 201", got)
	}
	below := context.WithValue(context.Background(), keys.GPU_ATTACHED_ANCESTOR_CONTEXT_KEY, true)
	if got := controllerPID(below, m, 201); got != 100 {
		t.Fatalf("controllerPID with the context key = %d, want 100", got)
	}
	if got := controllerPID(below, m, 400); got != 400 {
		t.Fatalf("controllerPID with no attached ancestor = %d, want 400", got)
	}
}

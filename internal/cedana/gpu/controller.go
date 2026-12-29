package gpu

// Internal definitions for the GPU controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"buf.build/gen/go/cedana/cedana-gpu/grpc/go/gpu/gpugrpc"
	"buf.build/gen/go/cedana/cedana-gpu/protocolbuffers/go/gpu"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/config"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/logging"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/gofrs/flock"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
)

const (
	CONTROLLER_PROCESS_NAME           = "cedana-gpu-controller"
	CONTROLLER_ADDRESS_FORMATTER      = "unix://%s/cedana-gpu-controller-%s.sock"
	CONTROLLER_SOCKET_FORMATTER       = "%s/cedana-gpu-controller-%s.sock"
	CONTROLLER_SOCKET_PATTERN         = "cedana-gpu-controller-(.*).sock"
	CONTROLLER_SHM_FILE_FORMATTER     = "/dev/shm/cedana-gpu.%s"
	CONTROLLER_SHM_FILE_PATTERN       = "/dev/shm/cedana-gpu.(.*)"
	CONTROLLER_HOSTMEM_FILE_FORMATTER = "/dev/shm/cedana-gpu.%s.misc/hostmem-%d"
	CONTROLLER_HOSTMEM_FILE_PATTERN   = "/dev/shm/cedana-gpu.(.*).misc/hostmem-(\\d+)"
	CONTROLLER_MISC_DIR_FORMATTER     = "/dev/shm/cedana-gpu.%s.misc"
	// Files registered host memory is moved onto when the application sets
	// CEDANA_GPU_HOSTREG_THP: "cedana-hostreg-<pid>-<n>-<size in hex>" in the controller's directory
	CONTROLLER_HOSTREG_FILE_FORMATTER      = "/dev/shm/cedana-gpu.%s.misc/%s"
	CONTROLLER_HOSTREG_FILE_PATTERN        = "/dev/shm/cedana-gpu.(.*).misc/(cedana-hostreg-\\d+-\\d+-([0-9a-f]+))$"
	CONTROLLER_BOOKING_LOCK_FILE_FORMATTER = "/dev/shm/cedana-gpu.%s.booking"
	CONTROLLER_TERMINATE_SIGNAL            = syscall.SIGTERM
	CONTROLLER_CHECK_SHM_COMMIT            = 32 * utils.MEBIBYTE // Health check backs only a little of the segment up front

	LOG_DIR_FORMATTER              = "%s/cedana-gpu.%s"
	LOG_DIR_PATTERN                = "(.*)/cedana-gpu.(.*)"
	INTERCEPTOR_LOG_FILE_PATTERN   = LOG_DIR_PATTERN + "/cedana-so-(\\d+).log"
	INTERCEPTOR_LOG_FILE_FORMATTER = LOG_DIR_FORMATTER + "/cedana-so-%d.log"
	TRACER_LOG_FILE_PATTERN        = LOG_DIR_PATTERN + "/cedana-tracer-(\\d+).log"
	TRACER_LOG_FILE_FORMATTER      = LOG_DIR_FORMATTER + "/cedana-tracer-%d.log"

	FREEZE_TIMEOUT    = 1 * time.Minute
	UNFREEZE_TIMEOUT  = 1 * time.Minute
	DUMP_TIMEOUT      = 10 * time.Minute
	RESTORE_TIMEOUT   = 10 * time.Minute
	HEALTH_TIMEOUT    = 30 * time.Second
	INFO_TIMEOUT      = 30 * time.Second
	TERMINATE_TIMEOUT = 10 * time.Second
	MAX_SYNC_FAILURES = 2
)

// CONTROLLER_DIAL_BACKOFF redials a controller's socket every 10-250 ms until it listens
var CONTROLLER_DIAL_BACKOFF = backoff.Config{
	BaseDelay:  10 * time.Millisecond,
	Multiplier: 1.6,
	Jitter:     0.2,
	MaxDelay:   250 * time.Millisecond,
}

// CONTROLLER_DIAL_TIMEOUT is how long one connection attempt may take (gRPC's default).
// Without it, gRPC gives each attempt only its backoff delay: 10 ms for the first.
const CONTROLLER_DIAL_TIMEOUT = 20 * time.Second

type controller struct {
	ID          string
	PID         uint32
	ParentPID   uint32
	Address     string
	AttachedPID uint32
	ShmSize     uint64
	ShmName     string
	UID         uint32
	GID         uint32
	Version     string

	ErrBuf      *bytes.Buffer
	Booking     *flock.Flock // To book the controller for use
	bookingMu   sync.Mutex   // Serializes Book in this process: Booking.TryLock succeeds again for a lock this handle holds
	Termination sync.Mutex   // To protect termination
	Terminating atomic.Bool  // To indicate if termination has begun, to avoid multiple concurrent terminations
	Terminated  chan int     // Closed when the controller process has exited
	syncFails   int          // Number of consecutive sync failures
	gpugrpc.ControllerClient
	*grpc.ClientConn
}

type controllerStatus int

const (
	CONTROLLER_STALE controllerStatus = iota
	CONTROLLER_FREE
	CONTROLLER_BUSY
)

///////////////////////
/// CONTROLLER POOL ///
///////////////////////

type pool struct {
	sync.Map
	tailLogs bool        // Ship the log files of the controllers in the pool, only the daemon does
	synced   atomic.Bool // Done with the first sync
}

// Adds a controller to the pool, unless it's already there, and ships its log files if the
// pool does. With resume, the controller was there before us, so its logs so far aren't ours.
func (p *pool) add(c *controller, resume bool) (added bool) {
	if _, loaded := p.LoadOrStore(c.ID, c); loaded {
		return false
	}
	if p.tailLogs && config.Global.GPU.LogDir != "" && logging.Level != zerolog.Disabled {
		go tailLogs(fmt.Sprintf(LOG_DIR_FORMATTER, config.Global.GPU.LogDir, c.ID), c.ID, c.Terminated, resume)
	}
	return true
}

// Get a specific GPU controller
func (p *pool) Get(id string) *controller {
	c, ok := p.Load(id)
	if !ok {
		return nil
	}
	return c.(*controller)
}

// Finds the GPU controller for the attached PID
func (p *pool) Find(attachedPID uint32) *controller {
	var found *controller
	p.Range(func(key, value any) bool {
		c := value.(*controller)
		if c.AttachedPID == attachedPID {
			found = c
			return false
		}
		return true
	})
	return found
}

// Returns a list of all GPU controllers grouped by free, busy, and remaining.
func (p *pool) List() (free []*controller, busy []*controller, stale []*controller, staleReason []string) {
	p.Range(func(key, value any) bool {
		c := value.(*controller)
		if c.Booking.Locked() {
			busy = append(busy, c)
			return true
		}
		status, reason := c.Status()
		switch status {
		case CONTROLLER_FREE:
			free = append(free, c)
		case CONTROLLER_BUSY:
			busy = append(busy, c)
		case CONTROLLER_STALE:
			staleReason = append(staleReason, reason)
			stale = append(stale, c)
		}
		return true
	})
	return free, busy, stale, staleReason
}

// Sync with all existing GPU controllers in the system
func (p *pool) Sync(ctx context.Context) (err error) {
	list, err := os.ReadDir(config.Global.GPU.SockDir)
	if err != nil {
		return fmt.Errorf("failed to read GPU sock directory: %w", err)
	}

	wg := sync.WaitGroup{}

	for _, entry := range list {
		name := entry.Name()
		matches := regexp.MustCompile(CONTROLLER_SOCKET_PATTERN).FindStringSubmatch(name)
		if len(matches) < 2 {
			continue
		}
		id := matches[1]
		if id == "" {
			continue
		}

		c := p.Get(id)
		discovered := c == nil

		if discovered {
			fileInfo, err := os.Lstat(fmt.Sprintf(CONTROLLER_SOCKET_FORMATTER, config.Global.GPU.SockDir, id))
			if err != nil {
				continue
			}

			// Open an existing booking file without O_CREATE: if another user owns it, the kernel's
			// fs.protected_regular sysctl denies O_CREATE opens in /dev/shm, even for root
			// (https://docs.kernel.org/admin-guide/sysctl/fs.html#protected-regular).
			// Controllers spawned manually (GPU debug mode) have no booking file, so create one for them.
			bookingPath := fmt.Sprintf(CONTROLLER_BOOKING_LOCK_FILE_FORMATTER, id)
			bookingFlag := os.O_RDWR
			if _, err := os.Stat(bookingPath); errors.Is(err, os.ErrNotExist) {
				bookingFlag |= os.O_CREATE
			}

			c = &controller{
				ID:         id,
				Address:    fmt.Sprintf(CONTROLLER_ADDRESS_FORMATTER, config.Global.GPU.SockDir, id),
				Booking:    flock.New(bookingPath, flock.SetFlag(bookingFlag)),
				UID:        fileInfo.Sys().(*syscall.Stat_t).Uid,
				GID:        fileInfo.Sys().(*syscall.Stat_t).Gid,
				Terminated: make(chan int, 1),
			}
		}

		if c.Booking.Locked() {
			// To avoid a race where an external controller is spawned and immediately booked by another process
			// but the AttachedPID is not yet set, and we would incorrectly assume the controller is free.
			continue
		}

		if !discovered && cgroupFrozen(c.PID) {
			continue
		}

		wg.Go(func() {
			err := c.Sync(ctx, false)
			if err == nil {
				c.syncFails = 0
			} else {
				c.syncFails++
				log.Ctx(ctx).Trace().Err(err).Str("ID", id).Msg("failed to sync with GPU controller")
			}
			if discovered {
				p.add(c, !p.synced.Load()) // Ones found in the first sync were likely spawned by an earlier daemon
			}
		})
	}

	wg.Wait()
	p.synced.Store(true)

	return nil
}

// Books a free GPU controller, and marks it as booked.
func (p *pool) Book(ctx context.Context) *controller {
	free, _, _, _ := p.List()
	for _, c := range free {
		if c.Book(ctx) {
			log.Debug().Str("ID", c.ID).Msg("booking free GPU controller")
			return c
		}
	}
	return nil
}

// Spawns a GPU controller, and marks it as booked.
func (p *pool) Spawn(ctx context.Context, binary string, env ...string) (c *controller, err error) {
	id := uuid.NewString()

	log.Ctx(ctx).Debug().Str("ID", id).Msg("spawning new GPU controller")

	c = &controller{
		ID:         id,
		ErrBuf:     &bytes.Buffer{},
		UID:        uint32(os.Getuid()),
		GID:        uint32(os.Getgid()),
		Terminated: make(chan int, 1),
	}

	cmd := exec.Command(
		binary,
		id,
		"--sock-dir",
		config.Global.GPU.SockDir,
	)

	isHealthCheck := utils.Getenv(env, "CEDANA_GPU_HEALTH_CHECK") == "1"

	var logDir string
	if !isHealthCheck && config.Global.GPU.LogDir != "" {
		logDir, err = EnsureLogDir(id, c.UID, c.GID)
		if err != nil {
			return nil, fmt.Errorf("failed to create GPU controller log directory: %w", err)
		}
		cmd.Args = append(cmd.Args, "--log-dir", logDir)
	}

	// We create a new process group and session to essentially daemonize the controller process.
	// So that workers of the controller can all be signaled together.

	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:                     true,  // Create a new session and process group for the controller
		GidMappingsEnableSetgroups: false, // Avoid permission issues when running as non-root user
	}

	if config.Global.GPU.LogDir == "" { // Means we can capture logs from stderr
		cmd.Stderr = io.MultiWriter(newLogWriter(id), c.ErrBuf)
	} else {
		cmd.Stderr = c.ErrBuf
	}

	cmd.Env = append(
		os.Environ(),
		"CEDANA_GPU_SHM_SIZE="+fmt.Sprintf("%v", config.Global.GPU.ShmSize),
		"CEDANA_GPU_SHM_COMMIT="+fmt.Sprintf("%v", config.Global.GPU.ShmCommit),
		// Read as 0/1, not true/false
		"CEDANA_GPU_IMAGE_FORCE_FALLBACK="+boolEnv(config.Global.GPU.ImageForceFallback),
		"CEDANA_GPU_DEDUP_ENABLED="+fmt.Sprintf("%v", config.Global.GPU.DedupEnabled),
		"CEDANA_GPU_TEMPLATES_ENABLED="+fmt.Sprintf("%v", config.Global.GPU.TemplatesEnabled),
		"CEDANA_GPU_RESTORE_NIC="+config.Global.GPU.RestoreNic,
		"CEDANA_GPU_DELTA_ENABLED="+fmt.Sprintf("%v", config.Global.GPU.DeltaEnabled),
		"CEDANA_GPU_VERIFY="+config.Global.GPU.Verify,
		"CEDANA_GPU_FILE_HASHES="+fileHashes(),
		"CEDANA_GPU_PROFILING_ENABLED="+fmt.Sprintf("%v", config.Global.GPU.ProfilingEnabled),
		"CEDANA_GPU_COMPUTE_SANITIZER="+fmt.Sprintf("%v", config.Global.GPU.ComputeSanitizer),
		"CEDANA_GPU_DIRECT_IO="+fmt.Sprintf("%v", config.Global.GPU.DirectIO),
		"CEDANA_GPU_DIRECT_IO_BTRFS_NOCOW="+fmt.Sprintf("%v", config.Global.GPU.DirectIOBtrfsNocow),
		"CEDANA_GPU_MEM_RING_BUF_SIZE="+fmt.Sprintf("%v", config.Global.GPU.MemRingBufSize),
		"CEDANA_GPU_SHM_TMPFS="+fmt.Sprintf("%v", config.Global.GPU.ShmTmpfs),
		// Restores attach twice: at CRIU's setup-namespaces hook and post-restore (see CRIUCallback)
		"CEDANA_GPU_ATTACH_STAGED=1",
	)

	cmd.Env = append(cmd.Env, env...)

	c.Address = fmt.Sprintf(CONTROLLER_ADDRESS_FORMATTER, config.Global.GPU.SockDir, id)
	c.Booking, err = newBooking(fmt.Sprintf(CONTROLLER_BOOKING_LOCK_FILE_FORMATTER, id))
	if err != nil {
		return nil, fmt.Errorf("failed to lock GPU controller booking: %w", err)
	}

	if logDir != "" {
		p.add(c, false)
	} else {
		p.Store(id, c)
	}

	defer func() {
		if err != nil {
			p.Terminate(ctx, id)
		}
	}()

	err = cmd.Start()
	if err != nil {
		return nil, fmt.Errorf(
			"failed to start GPU controller: %w",
			utils.GRPCErrorShort(err, c.ErrBuf.String()),
		)
	}

	c.PID = uint32(cmd.Process.Pid)
	c.ParentPID = uint32(os.Getpid())

	err = c.Sync(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to GPU controller: %w", err)
	}

	return c, err
}

// Booking must be held before calling Terminate
func (p *pool) Terminate(ctx context.Context, id string) {
	c := p.Get(id)
	if c == nil {
		return
	}

	c.Termination.Lock()
	defer c.Termination.Unlock()

	p.terminate(ctx, c)
}

// Like Terminate, but returns false at once when a dump or a restore holds Termination.
// Booking must be held
func (p *pool) TryTerminate(ctx context.Context, id string) bool {
	c := p.Get(id)
	if c == nil {
		return true
	}

	if !c.Termination.TryLock() {
		return false
	}
	defer c.Termination.Unlock()

	p.terminate(ctx, c)
	return true
}

// Forget removes a controller that another process terminated from the pool. Returns false when a dump or a
// restore holds Termination, or it is terminated here.
func (p *pool) Forget(c *controller) bool {
	if !c.Termination.TryLock() {
		return false
	}
	defer c.Termination.Unlock()

	if c.Terminating.Swap(true) {
		return false
	}
	p.Delete(c.ID)
	if c.ClientConn != nil {
		c.ClientConn.Close()
	}
	close(c.Terminated)
	return true
}

// Termination must be held
func (p *pool) terminate(ctx context.Context, c *controller) {
	id := c.ID
	log := log.Ctx(ctx).With().Str("ID", id).Uint32("PID", c.PID).Uint32("AttachedPID", c.AttachedPID).Logger()

	if c.Terminating.Load() {
		log.Debug().Msg("termination of GPU controller already in progress, skipping duplicate termination attempt")
		return
	}
	log.Debug().Msg("terminating GPU controller")

	c.Terminating.Store(true) // Indicate termination has begun, to avoid concurrent terminations
	defer os.Remove(fmt.Sprintf(CONTROLLER_BOOKING_LOCK_FILE_FORMATTER, id))
	defer os.Remove(fmt.Sprintf(CONTROLLER_SOCKET_FORMATTER, config.Global.GPU.SockDir, id))
	defer os.Remove(fmt.Sprintf(CONTROLLER_SHM_FILE_FORMATTER, id))
	defer os.RemoveAll(fmt.Sprintf(CONTROLLER_MISC_DIR_FORMATTER, id))
	defer os.Remove(operationFile(id))
	// The controller may have mounted a tmpfs there (and unmounts it when it exits normally)
	defer unix.Unmount(fmt.Sprintf(CONTROLLER_MISC_DIR_FORMATTER, id), unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW)
	defer c.Booking.Close()
	defer close(c.Terminated) // Signal that the controller has exited

	defer p.Delete(id) // Remove from the pool

	if c.ClientConn != nil {
		c.ClientConn.Close()
		c.ClientConn = nil
		c.ControllerClient = nil
	}

	if c.PID == 0 || !c.mayName(c.PID) {
		return
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	syscall.Kill(int(c.PID), CONTROLLER_TERMINATE_SIGNAL)

	waitCtx, cancel := context.WithTimeout(ctx, TERMINATE_TIMEOUT)
	defer cancel()

	if int(c.ParentPID) == os.Getpid() { // If we spawned it, then reap it
		process, err := os.FindProcess(int(c.PID))
		if err != nil {
			return
		}
		exited := make(chan *os.ProcessState, 1)
		go func() {
			state, err := process.Wait()
			if err != nil {
				log.Trace().Err(err).Msg("GPU controller Wait()")
			}
			exited <- state
		}()
		var state *os.ProcessState
		select {
		case state = <-exited:
		case <-waitCtx.Done():
			killControllerGroup(log, c.PID)
			state = <-exited
		}
		c.Terminated <- state.ExitCode()
		log.Debug().Int("status", state.ExitCode()).Msg("GPU controller exited")
	} else { // Otherwise, just wait for it to exit
		c.Terminated <- <-utils.WaitForPidCtx(waitCtx, c.PID)
		if waitCtx.Err() != nil {
			killControllerGroup(log, c.PID)
		}
		log.Debug().Str("status", "unknown").Msg("GPU controller exited")
	}
}

// Kills the controller with its workers, which share its process group
func killControllerGroup(log zerolog.Logger, pid uint32) {
	log.Warn().Dur("timeout", TERMINATE_TIMEOUT).Msg("GPU controller did not exit after termination signal, killing it with its workers")
	syscall.Kill(-int(pid), syscall.SIGKILL)
}

// unfreeze resumes the GPU of a dumped process
func unfreeze(ctx context.Context, log zerolog.Logger, controller *controller) error {
	// NOTE: Unfreeze must complete even if parent context is cancelled, so process can resume
	waitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), UNFREEZE_TIMEOUT)
	defer cancel()

	// Cancel on early external termination, and end with this call
	go func() {
		select {
		case <-controller.Terminated:
			cancel()
		case <-waitCtx.Done():
		}
	}()

	log.Info().Msg("GPU unfreeze starting")

	start := time.Now()
	_, err := controller.Unfreeze(waitCtx, &gpu.UnfreezeReq{})
	profiling.AddStep(ctx, "gpu unfreeze", start, 0, err)
	if err != nil {
		log.Error().Err(err).Msg("failed to unfreeze GPU")
	}

	return utils.GRPCError(err)
}

func (p *pool) CRIUCallback(id string) *criu_client.NotifyCallback {
	callback := &criu_client.NotifyCallback{Name: "gpu"}
	logger := func(ctx context.Context) zerolog.Logger {
		return log.Ctx(ctx).With().Str("plugin", "gpu").Str("ID", id).Logger()
	}

	// Set once the freeze succeeds, so a dump that stops before the GPU dump still unfreezes
	var frozen bool

	callback.InitializeDumpFunc = func(ctx context.Context, opts *criu_proto.CriuOpts) error {
		pid := uint32(opts.GetPid())
		log := logger(ctx).With().Uint32("PID", pid).Logger()

		frozen = false

		controller := p.Get(id)
		if controller == nil {
			return fmt.Errorf("GPU controller not found, is the process still running?")
		}

		// Required to ensure the controller does not get terminated while dumping. Otherwise, CRIU might discover
		// 'ghost files' as the GPU controller deletes the shared memory file on termination.
		controller.Termination.Lock()
		if controller.Terminating.Load() {
			// Terminated while we waited for the lock (e.g. its job just exited): its client is gone
			controller.Termination.Unlock()
			return fmt.Errorf("GPU controller was terminated, is the process still running?")
		}

		waitCtx, cancel := context.WithTimeout(ctx, FREEZE_TIMEOUT)
		defer cancel()

		// Cancel on early external termination, and end with this call
		go func() {
			select {
			case <-controller.Terminated:
				cancel()
			case <-waitCtx.Done():
			}
		}()

		log.Info().Msg("GPU freeze starting")

		start := time.Now()
		beginOperation(ctx, id, start)
		_, err := controller.Freeze(waitCtx, &gpu.FreezeReq{})
		profiling.AddStep(ctx, "gpu freeze", start, 0, err)
		if err != nil {
			// CRIU does not call FinalizeDump after a failed InitializeDump, so the lock must
			// go here. Kept, it blocks the pool's sync in Terminate, and every later dump with it.
			endOperation(id)
			controller.Termination.Unlock()
			log.Error().Err(err).Msg("failed to freeze GPU")
			return fmt.Errorf("failed to freeze GPU: %v", utils.GRPCError(err))
		}

		frozen = true

		return nil
	}

	// Add pre-dump hook for GPU dump. We freeze the GPU controller so we can
	// do the GPU dump in parallel to CRIU dump.
	var dumpErr chan error
	callback.PreDumpFunc = func(ctx context.Context, opts *criu_proto.CriuOpts) error {
		pid := uint32(opts.GetPid())
		log := logger(ctx).With().Uint32("PID", pid).Logger()

		controller := p.Get(id)

		// Begin GPU dump in parallel to CRIU dump

		dumpErr = make(chan error, 1)
		hasher := hasherOf(ctx)
		hasher.start()

		go func() {
			defer close(dumpErr)
			var resp *gpu.DumpResp
			var err error
			defer func() { hasher.finish(resp.GetVerify().GetChecksum(), resp.GetParentDir()) }()

			waitCtx, cancel := context.WithTimeout(ctx, DUMP_TIMEOUT)
			defer cancel()

			// Cancel on early external termination
			go func() {
				<-controller.Terminated
				cancel()
			}()

			log.Info().Msg("GPU dump starting")

			// A controller that isn't root's writes its files as its user, beside CRIU. The directory
			// is that user's only for as long.
			if os.Geteuid() == 0 && controller.UID != 0 && !opts.GetStream() {
				dir := fmt.Sprintf("/proc/self/fd/%d", opts.GetImagesDirFd())
				if err = os.Chown(dir, int(controller.UID), int(controller.GID)); err != nil {
					dumpErr <- fmt.Errorf("failed to let the GPU controller write the checkpoint: %w", err)
					return
				}
				defer func() {
					if takeErr := takeBack(dir); err == nil && takeErr != nil {
						dumpErr <- fmt.Errorf("failed to take the checkpoint back from the GPU controller: %w", takeErr)
					}
				}()
			}

			start := time.Now()
			resp, err = controller.Dump(waitCtx, &gpu.DumpReq{
				Dir:          opts.GetImagesDir(),
				Stream:       opts.GetStream(),
				LeaveRunning: opts.GetLeaveRunning(),
			})
			profiling.AddStep(ctx, "gpu dump", start, gpuProfileBytes(resp.GetProfile()), err)
			if err != nil {
				log.Error().Err(err).Msg("failed to dump GPU")
				dumpErr <- fmt.Errorf("failed to dump GPU: %v", utils.GRPCError(err))
				return
			}
			addGPUProfileToProfiling(ctx, resp.GetProfile())
			log.Info().Str("checksum", resp.GetVerify().GetChecksum()).Msg("GPU state checksum")
			setChecksum(ctx, resp.GetVerify().GetChecksum())
		}()
		return nil
	}

	// Wait for GPU dump to finish before finalizing the dump
	callback.PostDumpFunc = func(ctx context.Context, opts *criu_proto.CriuOpts) error {
		if dumpErr == nil { // Dump was never started
			return nil
		}
		return <-dumpErr
	}

	callback.FinalizeDumpFunc = func(ctx context.Context, opts *criu_proto.CriuOpts, criuErr error) error {
		pid := uint32(opts.GetPid())
		log := logger(ctx).With().Uint32("PID", pid).Logger()

		controller := p.Get(id)
		defer controller.Termination.Unlock()
		defer endOperation(id)

		if dumpErr == nil { // Dump was never started
			if !frozen {
				return nil
			}
			// The freeze succeeded, but the dump stopped before the GPU dump, for example
			// on a later callback's InitializeDump. The process must run again.
			return unfreeze(ctx, log, controller)
		}

		// CRIU may have failed and PostDumpFunc may have never
		// been called so check dumpErr here as well
		err := <-dumpErr // Ensure GPU dump has finished before unfreezing

		if !opts.GetLeaveRunning() && criuErr == nil {
			return err
		}

		return errors.Join(err, unfreeze(ctx, log, controller))
	}

	callback.InitializeRestoreFunc = func(ctx context.Context, opts *criu_proto.CriuOpts) error {
		controller := p.Get(id)
		if controller == nil {
			return fmt.Errorf("GPU controller not found, is the process still running?")
		}

		// Required to ensure the controller does not get terminated while restoring. This is to avoid deleting
		// the controller instance in memory, leading to segfaults.
		controller.Termination.Lock()
		if controller.Terminating.Load() {
			// Terminated while we waited for the lock: its client is gone
			controller.Termination.Unlock()
			return fmt.Errorf("GPU controller was terminated before the restore")
		}

		return nil
	}

	// Add pre-restore hook for GPU restore, that begins GPU restore in parallel
	// to CRIU restore. We instead block at post-restore, to maximize concurrency.
	var restoreErr chan error
	var restoreProfile *gpu.GpuProfile
	callback.PreRestoreFunc = func(ctx context.Context, opts *criu_proto.CriuOpts) error {
		log := logger(ctx)
		restoreErr = make(chan error, 1)
		restoreProfile = nil
		go func() {
			defer close(restoreErr)

			waitCtx, cancel := context.WithTimeout(ctx, RESTORE_TIMEOUT)
			defer cancel()

			controller := p.Get(id)

			// Cancel on early external termination
			go func() {
				<-controller.Terminated
				cancel()
			}()

			log.Info().Msg("GPU restore starting")

			req := &gpu.RestoreReq{Dir: opts.GetImagesDir(), Stream: opts.GetStream()}

			// A restore onto other GPUs than the checkpoint's (see RESTORE_DEVICE_MINORS_CONTEXT_KEY):
			// the controller's staged workers start before CRIU's post-restore hook creates the
			// nodes for those GPUs in the restored /dev, so the controller creates them first.
			if minors, ok := ctx.Value(RESTORE_DEVICE_MINORS_CONTEXT_KEY).([]int); ok {
				for _, minor := range minors {
					req.DeviceMinors = append(req.DeviceMinors, uint32(minor))
				}
				log.Debug().Ints("minors", minors).Msg("restoring GPU onto allocated devices")
			}

			start := time.Now()
			resp, err := controller.Restore(waitCtx, req)
			profiling.AddStep(ctx, "gpu restore", start, gpuProfileBytes(resp.GetProfile()), err)
			if err != nil {
				log.Error().Err(err).Msg("failed to restore GPU")
				restoreErr <- fmt.Errorf("failed to restore GPU: %v", utils.GRPCError(err))
				return
			}
			verify := resp.GetRestoreStats().GetVerify()
			log.Info().Str("checksum", verify.GetChecksum()).Msg("GPU restore complete")

			restoreProfile = resp.GetProfile()
			setChecksum(ctx, verify.GetChecksum())

			// Sent to restoreErr before PreResume, so a strict mismatch kills the process unresumed
			if err := checkChecksum(ctx, verify); err != nil {
				log.Error().Err(err).Msg("rejecting GPU restore")
				restoreErr <- err
				return
			}
			if err := checkFiles(ctx, verify); err != nil {
				log.Error().Err(err).Msg("rejecting GPU restore")
				restoreErr <- err
				return
			}
		}()
		return nil
	}

	// Update GPU controller with the restore PID (which can be a new PID). The controller is
	// attached twice (CEDANA_GPU_ATTACH_STAGED): once as soon as the restored root task and its
	// namespaces exist, so the controller's workers can enter them and restore device state
	// while CRIU is still restoring the process tree, and once more at post-restore, which
	// lets the workers touch the application itself.
	var restoredPid *int32
	attach := func(ctx context.Context, pid int32) error {
		controller := p.Get(id)
		restoredPid = &pid

		return controller.Attach(ctx, uint32(pid))
	}

	// setup-namespaces fires once the root task has created its namespaces, but they are
	// populated (mounts restored and pivoted, IPC objects recreated) only by
	// post-setup-namespaces, which carries no pid: attach there with the pid from here.
	var nsPid int32
	callback.SetupNamespacesFunc = func(ctx context.Context, pid int32) error {
		nsPid = pid
		return nil
	}
	callback.PostSetupNamespacesFunc = func(ctx context.Context) error {
		if nsPid == 0 {
			return nil
		}
		return attach(ctx, nsPid)
	}

	// In case there are no namespaces to restore CRIU calls this hook instead
	callback.SkipNamespacesFunc = attach

	callback.PostRestoreFunc = attach

	var restoreProfileOnce sync.Once
	callback.PreResumeFunc = func(ctx context.Context) error {
		err := <-restoreErr
		restoreProfileOnce.Do(func() {
			addGPUProfileToProfiling(ctx, restoreProfile)
		})
		if err != nil {
			// CRIU only logs a failed pre-resume script and resumes the tasks anyway, so we kill them
			// ourselves: they cannot run without their GPU state. CRIU's own teardown then stalls
			// forever on the killed, still-traced tasks; the CRIU client kills CRIU for that.
			if restoredPid != nil {
				syscall.Kill(int(*restoredPid), syscall.SIGKILL)
			}
		}
		return err
	}

	// Ensure we always wait for GPU restore to finish before finalizing the restore.
	callback.FinalizeRestoreFunc = func(ctx context.Context, opts *criu_proto.CriuOpts, criuErr error) (err error) {
		controller := p.Get(id)
		defer controller.Termination.Unlock()
		defer endOperation(id)

		if restoreErr == nil {
			return nil
		}

		// If CRIU restore failed, we don't wait for GPU restore to finish
		if criuErr == nil {
			err = <-restoreErr
		}
		if err != nil || criuErr != nil {
			// CRIU doesn't kill the process if this post-restore/post-resume hook fails, so we kill it ourselves.
			// Because it can't run since the GPU restore failed.
			if restoredPid != nil {
				syscall.Kill(int(*restoredPid), syscall.SIGKILL)
			}
		}
		return err
	}

	p.freezeWithPtrace(callback, id, logger)

	return callback
}

// takeBack makes root the owner of a checkpoint directory again that was a user's while their GPU controller
// wrote in it.
//
// SECURITY: root goes on to write files here, and to read and give away what is here, all by name. A link that
// the user left would lead that to any file, and a directory of theirs could get one at any time.
func takeBack(dir string) error {
	if err := os.Chown(dir, 0, 0); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && info.Sys().(*syscall.Stat_t).Uid != 0 {
			return fmt.Errorf("%s in it is not a file", entry.Name())
		}
	}
	return nil
}

// setChecksum hands the GPU state checksum to the adapter that asked for it in the context
// (see checksumKey). The adapter reads it only after the GPU dump/restore
// goroutine is done, once dumpErr/restoreErr is drained.
func setChecksum(ctx context.Context, checksum string) {
	if p, ok := ctx.Value(checksumKey).(*string); ok {
		*p = checksum
	}
}

// checkChecksum compares the checksum the restore read with the one recorded at dump. Only
// strict fails; an empty expected checksum (older or verify-off dump) is not checked.
func checkChecksum(ctx context.Context, verify *gpu.VerifySummary) error {
	want, _ := ctx.Value(expectedChecksumKey).(string)
	if want == "" || verify.GetChecksum() == want {
		return nil
	}
	err := fmt.Errorf("GPU state checksum mismatch: dump recorded %q, restore read %q", want, verify.GetChecksum())
	if verify.GetMode() == gpu.VerifyMode_VERIFY_STRICT {
		return err
	}
	if verify.GetMode() != gpu.VerifyMode_VERIFY_OFF {
		log.Ctx(ctx).Warn().Err(err).Msg("continuing: verify mode is not strict")
	}
	return nil
}

func (p *pool) Check(binary string) types.Check {
	return func(ctx context.Context) []*daemon.HealthCheckComponent {
		component := &daemon.HealthCheckComponent{Name: "status"}

		controller, err := p.Spawn(
			ctx,
			binary,
			fmt.Sprintf("CEDANA_GPU_SHM_COMMIT=%d", CONTROLLER_CHECK_SHM_COMMIT),
			fmt.Sprintf("CEDANA_GPU_HEALTH_CHECK=%d", 1),
		)
		if err != nil {
			component.Data = "failed"
			component.Errors = append(component.Errors, err.Error())
			return []*daemon.HealthCheckComponent{component}
		}
		defer p.Terminate(ctx, controller.ID)

		components, err := controller.WaitForHealthCheck(ctx, &gpu.HealthCheckReq{})
		if components == nil && err != nil {
			component.Data = "failed"
			component.Errors = append(component.Errors, fmt.Sprintf("Failed health check: %v", err))
			return []*daemon.HealthCheckComponent{component}
		}

		component.Data = "available"

		return append([]*daemon.HealthCheckComponent{component}, components...)
	}
}

// newBooking creates the lock file at path, and returns it locked, until whoever spawned the
// controller sets it free. Only this creates the file (and Sync, for a controller started by hand): a sync may still try to book a controller that
// has just been terminated, and would otherwise leave a file behind that nobody removes.
func newBooking(path string) (*flock.Flock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	file.Close()
	booking := flock.New(path, flock.SetFlag(os.O_RDWR))
	locked, err := booking.TryLock()
	if err == nil && !locked {
		err = errors.New("it is locked already")
	}
	if err != nil {
		return nil, errors.Join(err, os.Remove(path))
	}
	return booking, nil
}

//////////////////
/// CONTROLLER ///
//////////////////

func (c *controller) Book(ctx context.Context) bool {
	c.bookingMu.Lock()
	defer c.bookingMu.Unlock()
	if c.Booking.Locked() { // booked by this process already (TryLock would report success again)
		return false
	}
	acquired, _ := c.Booking.TryLock()
	if !acquired {
		return false
	}
	// Another process may have attached it and released the booking since our last sync: ask the
	// controller, since a cached AttachedPID of 0 would let two containers share it.
	if err := c.Sync(ctx, false); err != nil {
		c.Booking.Unlock()
		return false
	}
	if status, _ := c.Status(); status != CONTROLLER_FREE { // Check it's still free
		c.Booking.Unlock()
		return false
	}
	return true
}

// binary is what the controller runs, also once another version is installed in its place.
func (c *controller) binary() string { return fmt.Sprintf("/proc/%d/exe", c.PID) }

// replaced is whether another version of the plugin was installed since the controller started. Its workload
// keeps it, but none gets it anew: a checkpoint may be of the version installed now.
func (c *controller) replaced() bool {
	exe, err := os.Readlink(c.binary())
	return err == nil && strings.HasSuffix(exe, " (deleted)")
}

func (c *controller) Status() (status controllerStatus, reason string) {
	if c.syncFails < MAX_SYNC_FAILURES && utils.PidRunning(c.PID) {
		if c.AttachedPID == 0 {
			shmSizeMatches := c.ShmSize == uint64(config.Global.GPU.ShmSize)
			credentialsMatch := c.UID == uint32(os.Getuid()) && c.GID == uint32(os.Getgid())
			if c.replaced() {
				reason = "controller of a GPU plugin that is not the installed one anymore"
			} else if shmSizeMatches && credentialsMatch {
				return CONTROLLER_FREE, "controller free and compatible"
			} else if !shmSizeMatches {
				reason = fmt.Sprintf("controller shm size mismatch (expected %d, got %d)", config.Global.GPU.ShmSize, c.ShmSize)
			} else if !credentialsMatch {
				reason = fmt.Sprintf("controller credentials mismatch (expected %d:%d, got %d:%d)", os.Getuid(), os.Getgid(), c.UID, c.GID)
			}
		} else if utils.PidRunning(c.AttachedPID) {
			return CONTROLLER_BUSY, "attached process is running"
		} else {
			reason = "attached process not running"
		}
	} else {
		reason = "controller process not running"
	}
	return CONTROLLER_STALE, reason
}

// Sync connects to the GPU controller. If already connected, it will refresh the controller info.
func (c *controller) Sync(ctx context.Context, wait bool) (err error) {
	if c.Address == "" {
		return fmt.Errorf("controller address is not set")
	}

	if c.ClientConn == nil || c.ClientConn.GetState() == connectivity.Shutdown {
		opts := []grpc.DialOption{
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			// A freshly spawned controller listens within ~150 ms, but gRPC's default backoff
			// waits ~1 s before redialing a socket that wasn't there yet: retry quickly instead.
			// It is a local Unix socket, so fast retries are cheap.
			grpc.WithConnectParams(grpc.ConnectParams{
				Backoff:           CONTROLLER_DIAL_BACKOFF,
				MinConnectTimeout: CONTROLLER_DIAL_TIMEOUT,
			}),
		}
		conn, err := grpc.NewClient(c.Address, opts...)
		if err != nil {
			return fmt.Errorf(
				"failed to create GPU controller client: %w",
				utils.GRPCErrorShort(err, c.ErrBuf.String()),
			)
		}
		c.ClientConn = conn
		c.ControllerClient = gpugrpc.NewControllerClient(conn)

	}

	var info *gpu.InfoResp

	if wait {
		info, err = c.WaitForInfo(ctx, &gpu.InfoReq{})
	} else {
		// The caller's context can have no deadline (the pool's background loop, a dump
		// from the CLI): a controller that does not answer must not hold the pool sync,
		// and every dump waiting on it, for ever.
		infoCtx, cancel := context.WithTimeout(ctx, INFO_TIMEOUT)
		info, err = c.Info(infoCtx, &gpu.InfoReq{})
		cancel()
	}
	if err != nil {
		return err
	}

	for _, pid := range []uint32{info.GetPID(), info.GetAttachedPID()} {
		if utils.PidRunning(pid) && !c.mayName(pid) {
			c.PID, c.AttachedPID = 0, 0
			return fmt.Errorf("GPU controller of UID %d names PID %d, which is not that user's", c.UID, pid)
		}
	}

	if info.GetAttachedPID() != 0 {
		c.AttachedPID = info.GetAttachedPID()
	}
	c.ShmSize = info.GetShmSize()
	c.ShmName = info.GetShmName()
	c.Version = info.GetVersion()
	c.PID = info.GetPID()

	return err
}

// mayName is whether what the controller says of the PID counts.
//
// SECURITY: any user may put a socket where controllers have theirs, and answer on it. We signal the PID that
// a controller has, and dump the process it says it is attached to through it: both must be its user's own.
func (c *controller) mayName(pid uint32) bool {
	if c.UID == 0 {
		return true
	}
	p, err := process.NewProcess(int32(pid))
	if err != nil {
		return false
	}
	uids, err := p.Uids()
	return err == nil && !slices.ContainsFunc(uids, func(uid uint32) bool { return uid != c.UID })
}

// Forcefully attach to a PID, so that on next Info call, the controller will return this as the attached PID.
// deviceMinors are the GPUs a run's container is allocated, which its GPU workers are confined to.
func (c *controller) Attach(ctx context.Context, pid uint32, deviceMinors ...int) (err error) {
	req := &gpu.AttachReq{PID: pid}
	for _, minor := range deviceMinors {
		req.DeviceMinors = append(req.DeviceMinors, uint32(minor))
	}
	_, err = c.ControllerClient.Attach(ctx, req)
	if err != nil {
		return utils.GRPCErrorShort(err, c.ErrBuf.String())
	}
	c.AttachedPID = pid

	return nil
}

// WaitForInfo gets info from the GPU controller, blocking on connection until ready.
// This can be used as a proxy to wait for the controller to be ready.
func (c *controller) WaitForInfo(ctx context.Context, req *gpu.InfoReq) (*gpu.InfoResp, error) {
	waitCtx, cancel := context.WithTimeout(ctx, INFO_TIMEOUT)
	defer cancel()

	// Cancel on early termination
	go func() {
		<-c.Terminated
		cancel()
	}()

	resp, err := c.Info(waitCtx, req, grpc.WaitForReady(true))
	if err != nil {
		return nil, utils.GRPCErrorShort(err, c.ErrBuf.String())
	}

	return resp, nil
}

// Health checks the GPU controller, blocking on connection until ready.
// This can be used as a proxy to wait for the controller to be ready.
func (c *controller) WaitForHealthCheck(ctx context.Context, req *gpu.HealthCheckReq) ([]*daemon.HealthCheckComponent, error) {
	waitCtx, cancel := context.WithTimeout(ctx, HEALTH_TIMEOUT)
	defer cancel()

	// Cancel on early termination
	go func() {
		<-c.Terminated
		cancel()
	}()

	resp, err := c.HealthCheck(waitCtx, req, grpc.WaitForReady(true))
	var components []*daemon.HealthCheckComponent
	if resp != nil {
		for _, component := range resp.Components {
			components = append(components, &daemon.HealthCheckComponent{
				Name:     component.Name,
				Data:     component.Data,
				Warnings: component.Warnings,
				Errors:   component.Errors,
			})
		}
	}
	if err != nil {
		return components, utils.GRPCErrorShort(err, c.ErrBuf.String())
	}

	return components, nil
}

///////////////
/// HELPERS ///
///////////////

func EnsureLogDir(id string, uid, gid uint32) (string, error) {
	dir := fmt.Sprintf(LOG_DIR_FORMATTER, config.Global.GPU.LogDir, id)
	err := os.MkdirAll(dir, 0o755)
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return "", err
	}
	return dir, os.Chown(dir, int(uid), int(gid))
}

// ShareWithJob gives a controller's shared memory segment and run directory to the job it now
// serves. The controller makes both private, as it exists before any job does.
//
// A host job (process, slurm) gets them for its user and group only. A container reaches them
// through its own bind mounts, which other containers don't have, and its processes may run
// as any user, so there they are open to all.
func ShareWithJob(id, jobType string, uid, gid uint32) error {
	paths := map[string]os.FileMode{
		fmt.Sprintf(CONTROLLER_SHM_FILE_FORMATTER, id): 0o666,
		fmt.Sprintf(CONTROLLER_MISC_DIR_FORMATTER, id): 0o777,
	}
	hostJob := jobType == "process" || jobType == "slurm"
	for path, mode := range paths {
		// The controller makes them while it starts, which may still be under way
		for wait := 0; ; wait++ {
			if _, err := os.Lstat(path); err == nil {
				break
			} else if wait == 500 {
				return fmt.Errorf("GPU controller did not create %s: %w", path, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if hostJob {
			mode &^= 0o007
			if err := os.Lchown(path, int(uid), int(gid)); err != nil {
				return err
			}
		}
		if err := os.Chmod(path, mode); err != nil {
			return err
		}
	}
	return nil
}

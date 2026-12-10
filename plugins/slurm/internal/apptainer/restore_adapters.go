package apptainer

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/channel"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/keys"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/types"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	holderReadyTimeout    = 30 * time.Second
	containerBundleDir    = "/.cedana-bundle"
	containerHolderPause  = "/.cedana-bundle/holder-pause"
	containerReadyDir     = "/.cedana-ready"
	holderShutdownTimeout = 5 * time.Second
)

// holderHandle represents a live Apptainer holder container keeping the .sif / overlay
// mounts and container namespaces alive while the restored payload runs.
type holderHandle struct {
	PID        uint32 // host PID of holder-pause inside the container
	Cmd        *exec.Cmd
	StageDir   string
	RecordPath string
	done       chan struct{}
}

// startWithoutCapabilities starts cmd from an OS thread whose inheritable and ambient
// capability sets are empty. Capability sets are per thread, and the child takes those of
// the thread that calls fork. The holder and each program that it executes thus get no
// capability from the engine, also when the program has inheritable file capabilities. A
// setuid file and a file with permitted file capabilities still get capabilities, as they
// do for each user: starter-suid of Apptainer is such a file. The thread is not
// used again: the goroutine ends while it is locked, and the Go runtime then ends the
// thread. cmd must not set Pdeathsig, because the end of the thread would send it.
func startWithoutCapabilities(cmd *exec.Cmd) error {
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Pdeathsig != 0 {
		return fmt.Errorf("startWithoutCapabilities: cmd must not set Pdeathsig")
	}
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // no unlock
		if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0); err != nil {
			errc <- fmt.Errorf("clear ambient capabilities: %w", err)
			return
		}
		hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
		var data [2]unix.CapUserData
		if err := unix.Capget(&hdr, &data[0]); err != nil {
			errc <- fmt.Errorf("capget: %w", err)
			return
		}
		data[0].Inheritable, data[1].Inheritable = 0, 0
		if err := unix.Capset(&hdr, &data[0]); err != nil {
			errc <- fmt.Errorf("clear inheritable capabilities: %w", err)
			return
		}
		errc <- cmd.Start()
	}()
	return <-errc
}

// Stop terminates holder-pause so Apptainer's starter cleanly unmounts the container
// FUSE/overlay mounts, and then removes any pre-mount overlay staging directory.
func (h *holderHandle) Stop() {
	if h == nil {
		return
	}
	if pidInt, ok := pidToInt(h.PID); ok {
		_ = syscall.Kill(pidInt, syscall.SIGTERM)
	}
	if h.Cmd != nil && h.Cmd.Process != nil {
		select {
		case <-h.done:
		case <-time.After(holderShutdownTimeout):
			_ = h.Cmd.Process.Kill()
			select {
			case <-h.done:
			case <-time.After(2 * time.Second):
			}
		}
	}
	if h.RecordPath != "" {
		_ = os.Remove(h.RecordPath)
	}
	if h.StageDir != "" {
		_ = os.RemoveAll(h.StageDir)
	}
}

func resolveApptainerBinary(saved string) (string, error) {
	if saved != "" {
		if info, err := os.Stat(saved); err == nil && !info.IsDir() {
			return saved, nil
		}
	}
	for _, name := range []string{"apptainer", "singularity"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", status.Errorf(codes.FailedPrecondition,
		"apptainer binary %q not found on restore node and neither apptainer nor singularity is on PATH", saved)
}

type restoreGPUConfig struct {
	ID            string
	LogDir        string
	PluginLibPath string
}

func resolveRestoreGPU(ctx context.Context, pm plugins.Manager) restoreGPUConfig {
	var cfg restoreGPUConfig
	if id, ok := ctx.Value(keys.GPU_ID_CONTEXT_KEY).(string); ok && id != "" {
		cfg.ID = id
	} else {
		cfg.ID = os.Getenv("CEDANA_GPU_ID")
	}
	if logDir, ok := ctx.Value(keys.GPU_LOG_DIR_CONTEXT_KEY).(string); ok && logDir != "" {
		cfg.LogDir = logDir
	} else if envDir := os.Getenv("CEDANA_GPU_LOG_DIR"); envDir != "" {
		cfg.LogDir = envDir
	} else if cfg.ID != "" && config.Global.GPU.LogDir != "" {
		cfg.LogDir = filepath.Join(config.Global.GPU.LogDir, "cedana-gpu."+cfg.ID)
	}
	if pm != nil {
		if p := pm.Get("gpu"); p != nil && p.IsInstalled() && len(p.LibraryPaths()) > 0 {
			cfg.PluginLibPath = p.LibraryPaths()[0]
		}
	}
	if cfg.PluginLibPath == "" && cfg.LogDir != "" {
		if resolved, err := filepath.EvalSymlinks(filepath.Join(cfg.LogDir, "libcuda.so.1")); err == nil {
			cfg.PluginLibPath = resolved
		}
	}
	return cfg
}

func hasContainFlag(args []string) bool {
	for _, a := range args {
		if a == "--contain" || a == "--containall" || a == "-c" || a == "-C" {
			return true
		}
		if len(a) > 1 && a[0] == '-' && a[1] != '-' {
			for i := 1; i < len(a); i++ {
				if a[i] == 'c' || a[i] == 'C' {
					return true
				}
				if a[i] == 'B' || a[i] == 'W' || a[i] == 'H' || a[i] == 'S' || a[i] == 'o' {
					break
				}
			}
		}
	}
	return false
}

func sanitizeHolderEnv(savedEnv []string, gpuEnabled bool, gpuCfg restoreGPUConfig, hasContain bool) []string {
	out := make([]string, 0, len(savedEnv)+6)
	for _, kv := range savedEnv {
		if strings.HasPrefix(kv, "LD_PRELOAD=") && strings.Contains(kv, "libcedana-apptainer.so") {
			continue
		}
		if gpuEnabled && (strings.HasPrefix(kv, "APPTAINERENV_CEDANA_GPU_") ||
			strings.HasPrefix(kv, "CEDANA_GPU_") ||
			strings.HasPrefix(kv, "APPTAINERENV_LD_PRELOAD=")) {
			continue
		}
		out = append(out, kv)
	}
	if gpuEnabled {
		if gpuCfg.ID != "" {
			out = append(out, "CEDANA_GPU_ID="+gpuCfg.ID, "APPTAINERENV_CEDANA_GPU_ID="+gpuCfg.ID)
		}
		if gpuCfg.LogDir != "" {
			out = append(out,
				"CEDANA_GPU_LOG_DIR="+gpuCfg.LogDir,
				"APPTAINERENV_CEDANA_GPU_LOG_DIR="+gpuCfg.LogDir,
				"APPTAINERENV_LD_PRELOAD="+filepath.Join(gpuCfg.LogDir, "libcuda.so.1"),
			)
		}
		if hasContain {
			out = append(out, "APPTAINERENV_CEDANA_GPU_SHM_DIR=/cedana-host-shm")
		}
	}
	return out
}

func appendRestoreGPUBinds(args []string, gpuCfg restoreGPUConfig, hasContain bool) []string {
	if gpuCfg.LogDir != "" {
		if info, err := os.Stat(gpuCfg.LogDir); err == nil && info.IsDir() {
			if gpuCfg.PluginLibPath != "" {
				linkPath := filepath.Join(gpuCfg.LogDir, "libcuda.so.1")
				if _, err := os.Lstat(linkPath); os.IsNotExist(err) {
					_ = os.Symlink(gpuCfg.PluginLibPath, linkPath)
				}
			}
			args = append(args, "-B", gpuCfg.LogDir+":"+gpuCfg.LogDir)
		}
	}
	pluginPath := gpuCfg.PluginLibPath
	if pluginPath == "" && gpuCfg.LogDir != "" {
		if resolved, err := filepath.EvalSymlinks(filepath.Join(gpuCfg.LogDir, "libcuda.so.1")); err == nil {
			pluginPath = resolved
		}
	}
	if pluginPath != "" {
		if resolved, err := filepath.EvalSymlinks(pluginPath); err == nil {
			pluginPath = resolved
		}
		pluginDir := filepath.Dir(pluginPath)
		if pluginDir != "" && pluginDir != gpuCfg.LogDir {
			args = append(args, "-B", pluginDir+":"+pluginDir+":ro")
		}
	}
	if hasContain {
		args = append(args, "-B", "/dev/shm:/cedana-host-shm")
	}
	return args
}

func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == name || strings.HasPrefix(a, name+"=") {
			return true
		}
	}
	return false
}

// resolveHolderHostPID resolves holder-pause's host PID given starter's host PID and
// the PID printed by holder-pause (which is the inner container NSpid when --pid is active).
func resolveHolderHostPID(starterHostPID int, reportedPID int32, pidIsolated bool) (uint32, error) {
	if starterHostPID <= 0 || starterHostPID > math.MaxInt32 {
		return 0, fmt.Errorf("invalid holder starter PID %d", starterHostPID)
	}
	if !pidIsolated && reportedPID > 0 {
		return uint32(reportedPID), nil
	}
	// Walk /proc descendants of starterHostPID to find the task whose inner NSpid == reportedPID.
	children, err := readProcChildren()
	if err != nil {
		return 0, err
	}
	starterPID := uint32(int32(starterHostPID))
	queue := []uint32{starterPID}
	seen := map[uint32]bool{starterPID: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, c := range children[cur] {
			if seen[c] {
				continue
			}
			seen[c] = true
			if inner, err := readInnerNSpid(c); err == nil && inner == reportedPID {
				return c, nil
			}
			queue = append(queue, c)
		}
	}
	return 0, fmt.Errorf("could not locate host PID for holder-pause (starter=%d, inner_pid=%d)", starterHostPID, reportedPID)
}

// launchHolder starts a fresh Apptainer holder container running static holder-pause
// and waits until holder-pause signals readiness through the bound ready directory.
func launchHolder(ctx context.Context, spec *containerSpec, stageDir string, jobID uint32) (*holderHandle, error) {
	return launchHolderWithGPU(ctx, spec, stageDir, jobID, resolveRestoreGPU(ctx, nil))
}

func launchHolderWithGPU(ctx context.Context, spec *containerSpec, stageDir string, jobID uint32, gpuCfg restoreGPUConfig) (*holderHandle, error) {
	if spec == nil {
		return nil, status.Error(codes.InvalidArgument, "nil containerSpec")
	}
	if _, err := os.Stat(spec.ImagePath); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"apptainer image %q is missing on restore node: %v", spec.ImagePath, err)
	}
	bin, err := resolveApptainerBinary(spec.Binary)
	if err != nil {
		return nil, err
	}
	holderPause := filepath.Join(criuBundleDir, "holder-pause")
	if _, err := os.Stat(holderPause); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"Apptainer holder helper %s is missing (run cedana-slurm setup on this node): %v", holderPause, err)
	}

	holderOverlayArgs := rewriteHolderOverlayArgs(spec.ContainerArgs, spec.Overlay, stageDir)
	holderArgs := append([]string(nil), holderOverlayArgs...)
	if spec.Namespaces != nil && spec.Namespaces.UTS && spec.Namespaces.Hostname != "" && !hasFlag(holderArgs, "--hostname") {
		holderArgs = append(holderArgs, "--hostname", spec.Namespaces.Hostname)
	}
	hasContain := hasContainFlag(holderArgs)
	if spec.GPUEnabled {
		holderArgs = appendRestoreGPUBinds(holderArgs, gpuCfg, hasContain)
	}

	// Bind a private 0700 host directory so holder-pause can signal its PID atomically
	// without relying on fd >= 3 inheritance across setuid starter-suid.
	readyDir, err := os.MkdirTemp("", ".cedana-holder-ready-*")
	if err != nil {
		return nil, fmt.Errorf("create holder ready dir: %w", err)
	}
	defer os.RemoveAll(readyDir)
	hostReadyFile := filepath.Join(readyDir, "pid")
	containerReadyFile := filepath.Join(containerReadyDir, "pid")

	holderArgs = append(holderArgs,
		"-B", criuBundleDir+":"+containerBundleDir+":ro",
		"-B", readyDir+":"+containerReadyDir,
		spec.ImagePath,
		containerHolderPause,
		containerReadyFile,
	)

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", os.DevNull, err)
	}
	defer devNull.Close()

	cmd := exec.Command(bin, append([]string{"exec"}, holderArgs...)...)
	if spec.WorkDir != "" {
		if info, err := os.Stat(spec.WorkDir); err == nil && info.IsDir() {
			cmd.Dir = spec.WorkDir
		}
	}
	cmd.Env = sanitizeHolderEnv(spec.Env, spec.GPUEnabled, gpuCfg, hasContain)
	// Run holder in its own session. The restored payload is a child of cedana-nsenter,
	// which is a child of the engine in the session of the batch task.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Point stdio to /dev/null so Apptainer warnings never alter job_%j.out before CRIU inherits stdio.
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull

	if err := startWithoutCapabilities(cmd); err != nil {
		return nil, status.Errorf(codes.Internal, "start Apptainer holder container: %v", err)
	}

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	var reportedPID int32
	deadline := time.NewTimer(holderReadyTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

waitReady:
	for {
		if raw, err := os.ReadFile(hostReadyFile); err == nil && len(raw) > 0 {
			p32, perr := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 32)
			if perr != nil || p32 <= 0 {
				_ = cmd.Process.Kill()
				<-done
				return nil, status.Errorf(codes.Internal, "invalid holder-pause PID %q: %v", string(raw), perr)
			}
			reportedPID = int32(p32)
			break waitReady
		}
		select {
		case <-done:
			return nil, status.Error(codes.Internal, "Apptainer holder exited before signaling readiness")
		case <-deadline.C:
			_ = cmd.Process.Kill()
			<-done
			return nil, status.Errorf(codes.DeadlineExceeded, "timed out after %s waiting for Apptainer holder container", holderReadyTimeout)
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			<-done
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}

	pidIsolated := spec.Namespaces != nil && spec.Namespaces.PID
	hostPID, err := resolveHolderHostPID(cmd.Process.Pid, reportedPID, pidIsolated)
	if err != nil {
		_ = cmd.Process.Kill()
		<-done
		return nil, status.Errorf(codes.Internal, "%v", err)
	}

	var recordPath string
	if jobID > 0 && cmd.Process.Pid > 1 {
		rec := launchRecord{
			Version:         1,
			JobID:           strconv.FormatUint(uint64(jobID), 10),
			StarterPID:      cmd.Process.Pid,
			Binary:          bin,
			Subcommand:      spec.Subcommand,
			ContainerArgs:   holderOverlayArgs,
			ImagePath:       spec.ImagePath,
			PayloadArgv:     spec.PayloadArgv,
			WorkDir:         spec.WorkDir,
			Env:             cmd.Env,
			GPUEnabled:      spec.GPUEnabled,
			PidShimInjected: spec.PidShimInjected,
		}
		if rec.Subcommand == "" {
			rec.Subcommand = "exec"
		}
		if raw, merr := json.MarshalIndent(rec, "", "  "); merr == nil {
			p := filepath.Join(recordDir, fmt.Sprintf("cedana-apptainer-%d-%d.json", jobID, cmd.Process.Pid))
			if os.WriteFile(p, raw, 0o600) == nil {
				recordPath = p
			}
		}
	}

	return &holderHandle{
		PID:        hostPID,
		Cmd:        cmd,
		StageDir:   stageDir,
		RecordPath: recordPath,
		done:       done,
	}, nil
}

// StartHolderForRestore detects checkpoints created from an Apptainer container
// (apptainer_container.json in opts.DumpFs). For non-Apptainer checkpoints it is a no-op.
// For Apptainer checkpoints it stages any writable overlay pre-mount, starts the holder
// container, sets req.Details.Slurm.PID = holder.PID for private mount extraction,
// configures opts.CRIU.SetNamespaceWrapper, and keeps the holder alive until the restored
// payload exits.
func StartHolderForRestore(next types.Restore) types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		spec, err := loadSpecFromDump(opts.DumpFs)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "load %s: %v", containerSpecFile, err)
		}
		if spec == nil {
			return next(ctx, opts, resp, req)
		}

		if _, err := os.Stat(nsenterPath); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition,
				"Apptainer namespace helper %s is missing (run cedana-slurm setup on this node): %v",
				nsenterPath, err)
		}

		jobID := req.GetDetails().GetSlurm().GetJobID()
		var stageDir string
		if spec.Overlay.IsWritable() {
			stageDir, err = stageOverlayForRestore(ctx, opts.DumpFs, spec.Overlay, jobID)
			if err != nil {
				return nil, err
			}
		}

		gpuCfg := resolveRestoreGPU(ctx, opts.Plugins)
		holder, err := launchHolderWithGPU(ctx, spec, stageDir, jobID, gpuCfg)
		if err != nil {
			if stageDir != "" {
				_ = os.RemoveAll(stageDir)
			}
			return nil, err
		}

		holderPIDInt, ok := pidToInt(holder.PID)
		if !ok {
			holder.Stop()
			return nil, status.Errorf(codes.Internal, "invalid Apptainer holder PID %d", holder.PID)
		}

		req.Details.Slurm.PID = holder.PID

		// The restore engine has the UID of the job in each mode.
		nsList := spec.Namespaces.MaskListFor(uint32(os.Getuid()), uint32(os.Getuid()))
		stageBase := fmt.Sprintf("/dev/shm/.cedana-%s", uuid.NewString()[:12])
		opts.CRIU.SetLauncher(newNsenterLauncher(nsenterPath, holderPIDInt, req.GetCriu().GetImagesDir(), stageBase, nsList, spec.Namespaces))

		log.Info().
			Uint32("holder_pid", holder.PID).
			Str("image", spec.ImagePath).
			Strs("namespaces", nsList).
			Str("overlay_stage", stageDir).
			Msg("Apptainer restore holder ready; configuring cedana-nsenter restore")

		innerCode, err := next(ctx, opts, resp, req)
		if err != nil {
			holder.Stop()
			return nil, err
		}

		// Keep holder alive while the restored payload runs; tear it down only after exit.
		exitCh := make(chan int, 1)
		go func() {
			exitStatus := 0
			if innerCode != nil {
				if c, ok := <-innerCode(); ok {
					exitStatus = c
				}
			}
			holder.Stop()
			exitCh <- exitStatus
			close(exitCh)
		}()

		return channel.Broadcaster(exitCh), nil
	}
}

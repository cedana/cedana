package apptainer

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/channel"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/plugins/slurm/pkg/keys"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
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

// HolderHandle represents a live Apptainer holder container keeping the .sif / overlay
// mounts and container namespaces alive while the restored payload runs.
type HolderHandle struct {
	PID      uint32 // host PID of holder-pause inside the container
	Cmd      *exec.Cmd
	StageDir string
	done     chan struct{}
}

// Stop terminates holder-pause so Apptainer's starter cleanly unmounts the container
// FUSE/overlay mounts, and then removes any pre-mount overlay staging directory.
func (h *HolderHandle) Stop() {
	if h == nil {
		return
	}
	if h.PID > 0 {
		_ = syscall.Kill(int(h.PID), syscall.SIGTERM)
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

func sanitizeHolderEnv(savedEnv []string, gpuEnabled bool) []string {
	out := make([]string, 0, len(savedEnv)+4)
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
		if id := os.Getenv("CEDANA_GPU_ID"); id != "" {
			out = append(out, "CEDANA_GPU_ID="+id, "APPTAINERENV_CEDANA_GPU_ID="+id)
		}
		if logDir := os.Getenv("CEDANA_GPU_LOG_DIR"); logDir != "" {
			out = append(out,
				"CEDANA_GPU_LOG_DIR="+logDir,
				"APPTAINERENV_CEDANA_GPU_LOG_DIR="+logDir,
				"APPTAINERENV_LD_PRELOAD="+filepath.Join(logDir, "libcuda.so.1"),
			)
		}
	}
	return out
}

func appendRestoreGPUBinds(args []string) []string {
	logDir := os.Getenv("CEDANA_GPU_LOG_DIR")
	if logDir == "" {
		return args
	}
	args = append(args, "-B", logDir+":"+logDir)
	if resolved, err := filepath.EvalSymlinks(filepath.Join(logDir, "libcuda.so.1")); err == nil {
		pluginDir := filepath.Dir(resolved)
		if pluginDir != "" && pluginDir != logDir {
			args = append(args, "-B", pluginDir+":"+pluginDir+":ro")
		}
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
func resolveHolderHostPID(starterHostPID int, reportedPID int, pidIsolated bool) (uint32, error) {
	if !pidIsolated && reportedPID > 0 {
		return uint32(reportedPID), nil
	}
	// Walk /proc descendants of starterHostPID to find the task whose inner NSpid == reportedPID.
	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return 0, err
	}
	children := make(map[uint32][]uint32)
	for _, e := range ents {
		p64, err := strconv.ParseUint(e.Name(), 10, 32)
		if err != nil {
			continue
		}
		p := uint32(p64)
		if ppid, ok := readProcPPID(p); ok {
			children[ppid] = append(children[ppid], p)
		}
	}
	queue := []uint32{uint32(starterHostPID)}
	seen := map[uint32]bool{uint32(starterHostPID): true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, c := range children[cur] {
			if seen[c] {
				continue
			}
			seen[c] = true
			if inner, err := readInnerNSpid(c); err == nil && int(inner) == reportedPID {
				return c, nil
			}
			queue = append(queue, c)
		}
	}
	return 0, fmt.Errorf("could not locate host PID for holder-pause (starter=%d, inner_pid=%d)", starterHostPID, reportedPID)
}

// LaunchHolder starts a fresh Apptainer holder container running static holder-pause
// and waits until holder-pause signals readiness over an inherited sync pipe.
func LaunchHolder(ctx context.Context, spec *ContainerSpec, stageDir string) (*HolderHandle, error) {
	if spec == nil {
		return nil, status.Error(codes.InvalidArgument, "nil ContainerSpec")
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

	holderArgs := RewriteHolderOverlayArgs(spec.ContainerArgs, spec.Overlay, stageDir)
	if spec.Namespaces != nil && spec.Namespaces.UTS && spec.Namespaces.Hostname != "" && !hasFlag(holderArgs, "--hostname") {
		holderArgs = append(holderArgs, "--hostname", spec.Namespaces.Hostname)
	}
	if spec.GPUEnabled {
		holderArgs = appendRestoreGPUBinds(holderArgs)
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
	cmd.Env = sanitizeHolderEnv(spec.Env, spec.GPUEnabled)
	// Point stdio to /dev/null so Apptainer warnings never alter job_%j.out before CRIU inherits stdio.
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull

	if err := cmd.Start(); err != nil {
		return nil, status.Errorf(codes.Internal, "start Apptainer holder container: %v", err)
	}

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	var reportedPID int
	deadline := time.NewTimer(holderReadyTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

waitReady:
	for {
		if raw, err := os.ReadFile(hostReadyFile); err == nil && len(raw) > 0 {
			p, perr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if perr != nil || p <= 0 {
				_ = cmd.Process.Kill()
				<-done
				return nil, status.Errorf(codes.Internal, "invalid holder-pause PID %q: %v", string(raw), perr)
			}
			reportedPID = p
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

	return &HolderHandle{
		PID:      hostPID,
		Cmd:      cmd,
		StageDir: stageDir,
		done:     done,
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
		spec, err := LoadSpecFromDump(opts.DumpFs)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "load %s: %v", ContainerSpecFile, err)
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
			stageDir, err = StageOverlayForRestore(ctx, opts.DumpFs, spec.Overlay, jobID)
			if err != nil {
				return nil, err
			}
		}

		holder, err := LaunchHolder(ctx, spec, stageDir)
		if err != nil {
			if stageDir != "" {
				_ = os.RemoveAll(stageDir)
			}
			return nil, err
		}

		req.Details.Slurm.PID = holder.PID

		nsList := spec.Namespaces.MaskList()
		stageBase := fmt.Sprintf("/dev/shm/.cedana-%s", uuid.NewString()[:12])
		opts.CRIU.SetNamespaceWrapper(nsenterPath, int(holder.PID), req.GetCriu().GetImagesDir(), stageBase, nsList)

		log.Info().
			Uint32("holder_pid", holder.PID).
			Str("image", spec.ImagePath).
			Strs("namespaces", nsList).
			Str("overlay_stage", stageDir).
			Msg("Apptainer restore holder ready; configuring cedana-nsenter restore")

		ctx = context.WithValue(ctx, keys.MNTNS_HANDLED_CONTEXT_KEY, true)
		ctx = context.WithValue(ctx, keys.APPTAINER_NS_HANDLED_CONTEXT_KEY, apptainerHandledNamespaceMap(spec.Namespaces))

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

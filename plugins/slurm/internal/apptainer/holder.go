package apptainer

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/rs/zerolog/log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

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
		if err := removeRestoredTree(h.StageDir); err != nil {
			log.Warn().Err(err).Str("stage_dir", h.StageDir).Msg("failed to remove the Apptainer overlay stage dir")
		}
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

// launchHolderWithGPU starts a fresh Apptainer holder container running static holder-pause
// and waits until holder-pause signals readiness through the bound ready directory.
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
	holderPause := filepath.Join(apptainerHelperDir, "holder-pause")
	if _, err := os.Stat(holderPause); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"Apptainer holder helper %s is missing (run cedana-slurm setup on this node): %v", holderPause, err)
	}

	holderOverlayArgs := rewriteHolderOverlayArgs(spec.ContainerArgs, spec.Overlay, stageDir)
	holderArgs := append([]string(nil), holderOverlayArgs...)
	if spec.Namespaces != nil && spec.Namespaces.UTS && spec.Namespaces.Hostname != "" && !hasFlag(holderArgs, "--hostname") {
		holderArgs = append(holderArgs, "--hostname", spec.Namespaces.Hostname)
	}
	hasContain := hasContainFlag(holderArgs, spec.Env)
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
		"-B", apptainerHelperDir+":"+containerBundleDir+":ro",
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
	// The launch record keeps the env before the overlay rewrite, as it keeps the args: a
	// later dump reads the overlays of the checkpoint from them.
	recordEnv := sanitizeHolderEnv(spec.Env, spec.GPUEnabled, gpuCfg, hasContain)
	cmd.Env = rewriteHolderOverlayEnv(recordEnv, spec.Overlay, stageDir)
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
		rec := holderLaunchRecord(spec, stageDir, jobID, cmd.Process.Pid, bin, recordEnv)
		p := filepath.Join(recordDir, fmt.Sprintf("cedana-apptainer-%d-%d.json", jobID, cmd.Process.Pid))
		if err := writeHolderRecord(p, rec); err != nil {
			// The restore can go on, but a later checkpoint of this job finds no container.
			log.Warn().Err(err).Str("record", p).Uint32("job_id", jobID).
				Msg("failed to write the launch record of the Apptainer restore holder; a later checkpoint of this job will not find the container")
		} else {
			recordPath = p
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

// holderLaunchRecord builds the launch record of a restore holder, which a later dump of the
// restored job reads. It records the checkpoint's ContainerArgs and env (before
// rewriteHolderOverlayEnv), not the holder's rewritten ones: for --writable-tmpfs, the
// holder's --overlay <stageDir> names a directory that is removed when the holder stops, so
// OverlayStageDir marks it as temporary instead.
func holderLaunchRecord(spec *containerSpec, stageDir string, jobID uint32, starterPID int, bin string, env []string) launchRecord {
	rec := launchRecord{
		Version:         1,
		JobID:           strconv.FormatUint(uint64(jobID), 10),
		StarterPID:      starterPID,
		Binary:          bin,
		Subcommand:      spec.Subcommand,
		ContainerArgs:   append([]string(nil), spec.ContainerArgs...),
		ImagePath:       spec.ImagePath,
		PayloadArgv:     spec.PayloadArgv,
		WorkDir:         spec.WorkDir,
		Env:             env,
		GPUEnabled:      spec.GPUEnabled,
		PidShimInjected: spec.PidShimInjected,
	}
	if spec.Overlay != nil && spec.Overlay.Mode == overlayWritableTmpfs {
		rec.OverlayStageDir = stageDir
	}
	if rec.Subcommand == "" {
		rec.Subcommand = "exec"
	}
	return rec
}

// writeHolderRecord writes rec to p as a new 0600 file. The record directory is world-
// writable, so p must not exist and must not be a symlink.
func writeHolderRecord(p string, rec launchRecord) error {
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		_ = os.Remove(p)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(p)
		return err
	}
	return nil
}

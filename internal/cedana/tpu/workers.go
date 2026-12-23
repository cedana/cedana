package tpu

// Tracks the workers of this process. Host.Find gives those of another process.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cedana/cedana/pkg/pjrt"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/rs/zerolog/log"
	"golang.org/x/sys/unix"
)

const (
	CHECKPOINT_TIMEOUT = 5 * time.Minute  // until the reply of `checkpoint`: freeze, drain and write
	EXIT_TIMEOUT       = 30 * time.Second // from the `ok` reply until the worker is gone
	RESTORE_TIMEOUT    = 5 * time.Minute  // until the worker logs `restore ... total`
	POLL_INTERVAL      = 100 * time.Millisecond
)

type worker struct {
	pid    int
	log    string        // host path of its log, empty for a worker of another process
	exited chan struct{} // closed when it exits, nil for a worker of another process
	code   int           // exit status, read after exited is closed
}

type Workers struct {
	host   Host
	logDir string
	mu     sync.Mutex
	own    map[uint32]*worker // by the PID of the container
}

func NewWorkers() *Workers {
	return &Workers{host: linuxHost{}, logDir: "/var/log", own: map[uint32]*worker{}}
}

// get returns the running worker of the container with PID pid
func (w *Workers) get(pid uint32) (*worker, error) {
	w.mu.Lock()
	wk, ok := w.own[pid]
	w.mu.Unlock()
	if ok && w.host.Alive(wk.pid) {
		return wk, nil
	}
	found, err := w.host.Find(pid)
	if err != nil {
		return nil, fmt.Errorf("find the TPU worker of PID %d: %w", pid, err)
	}
	if found == 0 {
		return nil, fmt.Errorf("no TPU worker runs in the mount namespace of PID %d", pid)
	}
	return &worker{pid: found}, nil
}

// wait waits for the worker to exit. The status is -1 for a worker of another process.
func (w *Workers) wait(wk *worker, timeout time.Duration) (int, error) {
	if wk.exited != nil {
		select {
		case <-wk.exited:
			return wk.code, nil
		case <-time.After(timeout):
			return 0, fmt.Errorf("TPU worker %d did not exit within %s", wk.pid, timeout)
		}
	}
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(POLL_INTERVAL) {
		if !w.host.Alive(wk.pid) {
			return -1, nil
		}
	}
	return 0, fmt.Errorf("TPU worker %d did not exit within %s", wk.pid, timeout)
}

// spawn starts the worker in the container of pid, with --restore dir if dir is set. offset is the log size before.
func (w *Workers) spawn(pid uint32, name string, env []string, dir string) (wk *worker, offset int64, err error) {
	real := utils.Getenv(env, pjrt.ENV_REAL)
	if real == "" {
		return nil, 0, fmt.Errorf("%s is not set in the container", pjrt.ENV_REAL)
	}
	path := filepath.Join(w.logDir, "cedana-pjrt-"+name+".log")
	out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, 0, fmt.Errorf("open the log of the TPU worker: %w", err)
	}
	defer out.Close() // the child has its own copy
	if offset, err = out.Seek(0, io.SeekEnd); err != nil {
		return nil, 0, fmt.Errorf("seek the log of the TPU worker: %w", err)
	}
	args := []string{pjrt.WORKER_PATH, "--socket", pjrt.SOCKET_PATH, "--real", real}
	if dir != "" {
		args = append(args, "--restore", dir)
	}
	cmd := &exec.Cmd{
		Path: pjrt.WORKER_PATH, Args: args, Env: workerEnv(env), Dir: "/", Stdout: out, Stderr: out,
		SysProcAttr: &syscall.SysProcAttr{Setsid: true}, // a signal to our process group does not reach it
	}
	if err := w.host.Start(pid, cmd); err != nil {
		return nil, 0, fmt.Errorf("start the TPU worker in the mount namespace of PID %d: %w", pid, err)
	}
	wk = &worker{pid: cmd.Process.Pid, log: path, exited: make(chan struct{})}
	w.mu.Lock()
	w.own[pid] = wk
	w.mu.Unlock()
	go func() {
		cmd.Wait()
		wk.code = cmd.ProcessState.ExitCode()
		close(wk.exited)
		w.mu.Lock()
		if w.own[pid] == wk {
			delete(w.own, pid)
		}
		w.mu.Unlock()
	}()
	log.Info().Uint32("PID", pid).Int("worker", wk.pid).Str("log", path).Msg("TPU worker started")
	return wk, offset, nil
}

func workerEnv(env []string) (out []string) {
	for _, kv := range env {
		tpu := strings.HasPrefix(kv, "TPU_") && !strings.HasPrefix(kv, pjrt.ENV_LIBRARY_PATH+"=")
		if tpu || strings.HasPrefix(kv, pjrt.ENV_REAL+"=") {
			out = append(out, kv)
		}
	}
	return out
}

func logName(jid string, pid uint32) string {
	if jid != "" {
		return filepath.Base(jid)
	}
	return strconv.Itoa(int(pid))
}

const (
	MODE_EXIT      = "exit"   // the worker exits after its dump: the dump stops the job
	MODE_DETACH    = "detach" // the worker drops the proxy and waits for `attach`: the job runs on
	ATTACH_TIMEOUT = 30 * time.Second
)

var RESTORED_LINE = regexp.MustCompile(`cedana-pjrt-worker: restore .*total [0-9.]+s`)

// dump has the worker write its state to the host directory dir, then exit or detach by mode.
// serving tells whether the worker replied `error`: it then thawed the proxy and serves on.
func (w *Workers) dump(ctx context.Context, pid uint32, wk *worker, dir, mode string) (serving bool, err error) {
	unmount, err := w.host.Mount(pid, dir, pjrt.IMAGES_MOUNT)
	if err != nil {
		return true, err // nothing sent to the worker yet
	}
	reply, err := w.host.Checkpoint(ctx, pid, pjrt.IMAGES_MOUNT, mode)
	switch {
	case err != nil: // the state of the worker is not known
	case strings.HasPrefix(reply, "error"):
		serving, err = true, fmt.Errorf("the TPU worker replied: %s", reply)
	case mode == MODE_EXIT:
		var code int
		if code, err = w.wait(wk, EXIT_TIMEOUT); err == nil && code > 0 {
			err = fmt.Errorf("the TPU worker exited with status %d after the checkpoint", code)
		}
	}
	if err == nil {
		log.Info().Uint32("PID", pid).Int("worker", wk.pid).Str("mode", mode).Str("reply", reply).Msg("TPU state dumped")
	}
	return serving, errors.Join(err, unmount())
}

// attach has a detached worker serve the proxy again
func (w *Workers) attach(ctx context.Context, pid uint32, wk *worker) error {
	if !w.host.Alive(wk.pid) {
		return fmt.Errorf("the TPU worker %d died during the dump", wk.pid)
	}
	reply, err := w.host.Attach(ctx, pid)
	if err != nil {
		return err
	}
	if reply != "ok" {
		return fmt.Errorf("the TPU worker replied to attach: %s", reply)
	}
	log.Info().Uint32("PID", pid).Int("worker", wk.pid).Msg("TPU worker attached after the dump")
	return nil
}

// kill kills the worker, which waits for `attach` with no limit once detached, and then the job
func (w *Workers) kill(pid uint32, wk *worker) {
	unix.Kill(-wk.pid, unix.SIGKILL) // its own process group, from Setsid
	unix.Kill(int(pid), unix.SIGKILL)
}

// restore spawns a worker with --restore from the host directory dir and waits until the
// state is on the chip again. On failure the worker is killed, and the caller kills pid.
func (w *Workers) restore(ctx context.Context, pid uint32, name string, env []string, dir string) error {
	if _, err := os.Stat(filepath.Join(dir, "meta.bin")); err != nil {
		return fmt.Errorf("the checkpoint has no TPU state: %w", err)
	}
	unmount, err := w.host.Mount(pid, dir, pjrt.IMAGES_MOUNT)
	if err != nil {
		return err
	}
	defer func() {
		if err := unmount(); err != nil { // the worker has read its files by then
			log.Warn().Err(err).Uint32("PID", pid).Msg("failed to unmount the TPU images")
		}
	}()
	wk, offset, err := w.spawn(pid, name, env, pjrt.IMAGES_MOUNT)
	if err != nil {
		return err
	}
	if err := w.waitRestored(ctx, wk, offset); err != nil {
		unix.Kill(-wk.pid, unix.SIGKILL) // its own process group, from Setsid
		return err
	}
	return nil
}

func (w *Workers) waitRestored(ctx context.Context, wk *worker, offset int64) error {
	deadline := time.NewTimer(RESTORE_TIMEOUT)
	defer deadline.Stop()
	tick := time.NewTicker(POLL_INTERVAL)
	defer tick.Stop()
	for {
		if restored(wk.log, offset) {
			return nil
		}
		select {
		case <-wk.exited:
			return fmt.Errorf("the TPU worker exited with status %d before the restore completed, see %s", wk.code, wk.log)
		case <-deadline.C:
			return fmt.Errorf("the TPU worker logged no restore completion within %s, see %s", RESTORE_TIMEOUT, wk.log)
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// restored tells whether the log has the restore completion line after offset
func restored(path string, offset int64) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	data, err := io.ReadAll(io.NewSectionReader(f, offset, 1<<20))
	return err == nil && RESTORED_LINE.Match(data)
}

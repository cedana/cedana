package criu

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
)

// SwrkCommand describes the process invocation returned by a SwrkSession.
type SwrkCommand struct {
	Bin          string
	Args         []string
	Env          []string
	ExtraFiles   []*os.File
	Detached     bool
	CustomCancel bool
	Setpgid      bool
}

// SwrkLauncher customizes how Criu spawns and communicates with criu swrk
// (for example, direct execution versus running swrk inside target namespaces).
type SwrkLauncher interface {
	// Open prepares a launch session for reqType given the RPC socket fd number.
	// Returning (nil, nil) uses direct criu swrk execution for this request.
	Open(reqType criu.CriuReqType, swrkFD int) (SwrkSession, error)
	// EntersNamespace reports whether this launcher enters the named Linux
	// namespace ("mnt", "pid", "net", "ipc", "uts", "user") directly.
	EntersNamespace(nsName string) bool
}

// SwrkSession represents one active swrk invocation started via a SwrkLauncher.
type SwrkSession interface {
	// Command returns the executable, arguments, extra environment, extra files
	// inherited after the RPC socket, and whether the process may outlive the
	// request context and parent thread.
	Command() SwrkCommand
	// OnStarted runs immediately after cmd.Start succeeds.
	OnStarted(ctx context.Context, proc *os.Process)
	// PrepareOpts returns the wire CriuOpts to marshal for the request without
	// mutating the caller's opts.
	PrepareOpts(opts *criu.CriuOpts) (*criu.CriuOpts, error)
	// OnResponse runs after a successful non-notify response. Returning a non-nil
	// RestoredProcess keeps the spawned process running after Cleanup for the
	// caller to Wait on.
	OnResponse(resp *criu.CriuResp) (*RestoredProcess, error)
	// Close releases session-owned resources.
	Close()
}

// SwrkPIDTranslator is implemented by a SwrkSession whose criu swrk runs in another PID
// namespace than the caller (a launcher that enters "pid"). The PIDs that criu reports in
// notify messages are in that namespace; HostPID gives the host PID of the same task.
type SwrkPIDTranslator interface {
	HostPID(pid int32) (int32, error)
}

// SwrkReadyWaiter is optionally implemented by a SwrkSession that must confirm child
// startup readiness (e.g., Wave 1 libcedana-root.so ACK) before any CRIU RPC is sent.
type SwrkReadyWaiter interface {
	WaitReady(ctx context.Context) error
}

// RestoredProcess identifies the restored root task when a SwrkLauncher reports
// a host PID and waiter process distinct from the raw CRIU RPC response.
type RestoredProcess struct {
	HostPID int
	Waiter  *os.Process
}

// SetLauncher configures an optional SwrkLauncher (nil restores direct criu swrk execution).
func (c *Criu) SetLauncher(l SwrkLauncher) {
	c.launcher = l
}

// EntersNamespace reports whether the configured launcher enters nsName directly.
func (c *Criu) EntersNamespace(nsName string) bool {
	return c.launcher != nil && c.launcher.EntersNamespace(nsName)
}

// RestoredProcess returns the host PID and waiter process for the last restore.
// When a launcher reported a custom RestoredProcess it is returned once; otherwise
// the PID from resp and os.FindProcess(pid) are returned.
func (c *Criu) RestoredProcess(resp *criu.CriuRestoreResp) (uint32, *os.Process) {
	if p := c.restored; p != nil {
		c.restored = nil
		return uint32(p.HostPID), p.Waiter
	}
	pid := uint32(resp.GetPid())
	proc, _ := os.FindProcess(int(pid))
	return pid, proc
}

// ExternalsConfig deduplicates opts.External and returns the CRIU configuration: the one
// opts.ConfigFile names, if any, then an "external" line for each config-safe key of
// opts.External. Keys that are not config-safe stay in opts.External.
func ExternalsConfig(opts *criu.CriuOpts) ([]byte, error) {
	opts.External = dedupe(opts.External)
	var buf bytes.Buffer
	if prev := opts.GetConfigFile(); prev != "" {
		b, err := os.ReadFile(prev)
		if err != nil {
			return nil, fmt.Errorf("read CRIU config file %s: %w", prev, err)
		}
		buf.Write(b)
		if len(b) > 0 && b[len(b)-1] != '\n' {
			buf.WriteByte('\n')
		}
	}
	inline := opts.External[:0]
	for _, k := range opts.External {
		if configSafe(k) {
			fmt.Fprintf(&buf, "external %s\n", k)
		} else {
			inline = append(inline, k)
		}
	}
	opts.External = inline
	return buf.Bytes(), nil
}

func (c *Criu) prepareWireOpts(opts *criu.CriuOpts) (*criu.CriuOpts, func(), error) {
	if opts == nil {
		return nil, nil, nil
	}
	if c.session != nil {
		wireOpts, err := c.session.PrepareOpts(opts)
		return wireOpts, nil, err
	}
	cfgPath, err := externalsToConfig(opts)
	var cleanup func()
	if cfgPath != "" {
		cleanup = func() { os.Remove(cfgPath) }
	}
	return opts, cleanup, err
}

func (c *Criu) closeSession() {
	if c.session != nil {
		c.session.Close()
		c.session = nil
	}
}

func (c *Criu) buildSwrkCmd(
	ctx context.Context,
	reqType criu.CriuReqType,
	srv *os.File,
	extraFiles []*os.File,
) (*exec.Cmd, error) {
	c.closeSession()
	swrkFD := 3 + len(extraFiles)
	spec := SwrkCommand{
		Bin:  c.swrkPath,
		Args: []string{"swrk", strconv.Itoa(swrkFD)},
	}
	if c.launcher != nil {
		sess, err := c.launcher.Open(reqType, swrkFD)
		if err != nil {
			return nil, err
		}
		if sess != nil {
			c.session = sess
			spec = sess.Command()
		}
	}
	var cmd *exec.Cmd
	if spec.Detached || spec.CustomCancel {
		cmd = exec.Command(spec.Bin, spec.Args...)
	} else {
		cmd = exec.CommandContext(ctx, spec.Bin, spec.Args...)
	}
	cmd.Env = append(criuEnv(), spec.Env...)
	cmd.ExtraFiles = append(append(extraFiles, srv), spec.ExtraFiles...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: spec.Setpgid,
	}
	if !spec.Detached {
		cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL // kill even if server dies suddenly
	}
	return cmd, nil
}

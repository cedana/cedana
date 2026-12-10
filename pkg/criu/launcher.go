package criu

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
)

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
	// Command returns the executable path, arguments, extra environment variables,
	// extra files inherited after the RPC socket, and whether the spawned process
	// may outlive the request context and parent thread.
	Command() (bin string, args []string, env []string, extra []*os.File, detached bool)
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
	bin := c.swrkPath
	args := []string{"swrk", strconv.Itoa(swrkFD)}
	var extraEnv []string
	var sessFiles []*os.File
	var detached bool
	if c.launcher != nil {
		sess, err := c.launcher.Open(reqType, swrkFD)
		if err != nil {
			return nil, err
		}
		if sess != nil {
			c.session = sess
			bin, args, extraEnv, sessFiles, detached = sess.Command()
		}
	}
	var cmd *exec.Cmd
	if detached {
		cmd = exec.Command(bin, args...)
	} else {
		cmd = exec.CommandContext(ctx, bin, args...)
	}
	cmd.Env = append(criuEnv(), extraEnv...)
	cmd.ExtraFiles = append(append(extraFiles, srv), sessFiles...)
	cmd.SysProcAttr = &syscall.SysProcAttr{}
	if !detached {
		cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL // kill even if server dies suddenly
	}
	return cmd, nil
}

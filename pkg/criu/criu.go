package criu

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
)

// Criu struct
type Criu struct {
	swrkCmd  *exec.Cmd
	swrkSk   *net.UnixConn
	swrkPath string

	// What swrk had to say, when the caller gave it no stderr of its own: the pipe, and the
	// tail of it once the pipe is done with
	swrkStderr *os.File
	swrkSaid   chan string
	// How swrk ended, for an operation that failed
	swrkExit string
	// Whether the operation failed on our side (a notify callback returned an error): swrk is
	// then given SWRK_FAIL_GRACE to finish its own teardown before it is killed, as its restore
	// teardown blocks forever once the restored tasks were killed while it still traced them.
	failed bool

	// Optional namespace wrapper (e.g. cedana-nsenter) used to run criu swrk inside an
	// Apptainer container's mount (and optional pid/net/ipc/uts/user) namespaces.
	nsWrap *nsWrapConfig
}

type nsWrapConfig struct {
	bin               string
	targetPID         int
	hostCkptDir       string
	stageBase         string
	namespaces        []string
	targetPIDOverride int32
}

func (w *nsWrapConfig) hasPIDNs() bool {
	for _, ns := range w.namespaces {
		if ns == "pid" {
			return true
		}
	}
	return false
}

func (w *nsWrapConfig) nsCSV() string {
	if len(w.namespaces) == 0 {
		return "mnt"
	}
	return strings.Join(w.namespaces, ",")
}

func (w *nsWrapConfig) swrkCommand(swrkFD int) (string, []string) {
	args := []string{
		strconv.Itoa(w.targetPID),
		w.hostCkptDir,
		w.stageBase,
	}
	if csv := w.nsCSV(); csv != "" && csv != "mnt" {
		args = append(args, csv)
	}
	args = append(args, "--", "swrk", strconv.Itoa(swrkFD))
	return w.bin, args
}

func isWrappedReqType(reqType criu.CriuReqType) bool {
	switch reqType {
	case criu.CriuReqType_DUMP, criu.CriuReqType_RESTORE, criu.CriuReqType_PRE_DUMP:
		return true
	default:
		return false
	}
}

// SWRK_FAIL_GRACE is how long a failed operation waits for swrk to exit before killing it.
const SWRK_FAIL_GRACE = 10 * time.Second

// MakeCriu returns the Criu object required for most operations
func MakeCriu() *Criu {
	return &Criu{
		swrkPath: "criu",
	}
}

// SetCriuPath allows setting the path to the CRIU binary
// if it is in a non standard location
func (c *Criu) SetCriuPath(path string) {
	c.swrkPath = path
}

// SetMountNamespaceWrapper configures criu swrk to run inside targetPID's mount
// namespace via bin (e.g. /usr/libexec/cedana/cedana-nsenter).
func (c *Criu) SetMountNamespaceWrapper(bin string, targetPID int, hostCkptDir, stageBase string) {
	c.SetNamespaceWrapper(bin, targetPID, hostCkptDir, stageBase, []string{"mnt"})
}

// SetNamespaceWrapper configures criu swrk to run inside targetPID's namespaces
// (a subset of user,net,ipc,uts,pid,mnt; must include mnt) via bin.
func (c *Criu) SetNamespaceWrapper(bin string, targetPID int, hostCkptDir, stageBase string, namespaces []string) {
	var nsCopy []string
	if len(namespaces) > 0 {
		nsCopy = append([]string(nil), namespaces...)
	} else {
		nsCopy = []string{"mnt"}
	}
	var prevOverride int32
	if c.nsWrap != nil {
		prevOverride = c.nsWrap.targetPIDOverride
	}
	c.nsWrap = &nsWrapConfig{
		bin:               bin,
		targetPID:         targetPID,
		hostCkptDir:       hostCkptDir,
		stageBase:         stageBase,
		namespaces:        nsCopy,
		targetPIDOverride: prevOverride,
	}
}

// SetTargetPIDOverride overrides the PID sent to CRIU in the DUMP/PRE_DUMP RPC
// request (e.g. the container-inner NSpid when cedana-nsenter joins a child PID
// namespace) without mutating the caller's host-PID CriuOpts.
func (c *Criu) SetTargetPIDOverride(pid int32) {
	if c.nsWrap != nil {
		c.nsWrap.targetPIDOverride = pid
	}
}

// ClearNamespaceWrapper disables any previously configured namespace wrapper.
func (c *Criu) ClearNamespaceWrapper() {
	c.nsWrap = nil
}

// Prepare sets up everything for the RPC communication to CRIU
func (c *Criu) Prepare(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, extraFiles ...*os.File) error {
	return c.prepareForReq(ctx, criu.CriuReqType_EMPTY, stdin, stdout, stderr, extraFiles...)
}

func (c *Criu) prepareForReq(ctx context.Context, reqType criu.CriuReqType, stdin io.Reader, stdout, stderr io.Writer, extraFiles ...*os.File) error {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_SEQPACKET|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}

	cln := os.NewFile(uintptr(fds[0]), "criu-xprt-cln")
	defer cln.Close()
	clnNet, err := net.FileConn(cln)
	if err != nil {
		return err
	}
	srv := os.NewFile(uintptr(fds[1]), "criu-xprt-srv")
	defer srv.Close()

	swrkFD := 3 + len(extraFiles)
	bin := c.swrkPath
	args := []string{"swrk", strconv.Itoa(swrkFD)}
	if c.nsWrap != nil && isWrappedReqType(reqType) {
		bin, args = c.nsWrap.swrkCommand(swrkFD)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = criuEnv()

	// Keep what swrk says for the error if it fails, when nobody else is listening. A pipe of
	// our own, as a writer would have exec copying in a goroutine that outlives Process.Wait.
	c.swrkStderr = nil
	var stderrW *os.File
	if stderr == nil {
		var err error
		c.swrkStderr, stderrW, err = os.Pipe()
		if err != nil {
			clnNet.Close()
			return err
		}
		cmd.Stderr = stderrW
	}
	cmd.ExtraFiles = append(extraFiles, srv)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Pdeathsig: syscall.SIGKILL, // kill even if server dies suddenly
	}

	// Pin this goroutine to its OS thread so that Pdeathsig does not
	// fire prematurely due to Go's M:N goroutine scheduling recycling
	// the thread that spawned swrk. Unlocked in Cleanup.
	runtime.LockOSThread()

	err = cmd.Start()
	if stderrW != nil {
		stderrW.Close() // the child has its copy
	}
	if err != nil {
		runtime.UnlockOSThread()
		clnNet.Close()
		if c.swrkStderr != nil {
			c.swrkStderr.Close()
			c.swrkStderr = nil
		}
		return err
	}

	c.swrkCmd = cmd
	c.swrkSk = clnNet.(*net.UnixConn)

	// Read as it comes, or swrk blocks on a full pipe before it can answer
	if c.swrkStderr != nil {
		r := c.swrkStderr
		c.swrkSaid = make(chan string, 1)
		go func() { c.swrkSaid <- tailOf(r) }()
	}

	return nil
}

// Cleanup cleans up
func (c *Criu) Cleanup() error {
	var errs []error
	if c.swrkCmd != nil {
		if err := c.swrkSk.Close(); err != nil {
			errs = append(errs, err)
		}
		c.swrkSk = nil
		// XXX: We don't use s.swrkCmd.Wait() because it can hang forever
		// since the stdin, stdout, and stderr copy might not be over.
		type waited struct {
			state *os.ProcessState
			err   error
		}
		done := make(chan waited, 1)
		go func() {
			state, err := c.swrkCmd.Process.Wait()
			done <- waited{state, err}
		}()
		var state *os.ProcessState
		var err error
		if c.failed {
			select {
			case w := <-done:
				state, err = w.state, w.err
			case <-time.After(SWRK_FAIL_GRACE):
				log.Warn().Int("pid", c.swrkCmd.Process.Pid).Dur("grace", SWRK_FAIL_GRACE).Msg("criu swrk did not exit after the failed operation, killing it")
				c.swrkCmd.Process.Kill()
				w := <-done
				state, err = w.state, w.err
			}
		} else {
			w := <-done
			state, err = w.state, w.err
		}
		if err != nil {
			// ECHILD means the process was already reaped (e.g. by the
			// embedding process's signal handler or the Go runtime).
			if !errors.Is(err, syscall.ECHILD) {
				errs = append(errs, fmt.Errorf("criu swrk failed: %w", err))
			}
		} else {
			c.swrkExit = state.String()
		}
		if c.swrkStderr != nil {
			// Something swrk left behind may still hold the pipe open; not for long
			var said string
			select {
			case said = <-c.swrkSaid:
			case <-time.After(time.Second):
				c.swrkStderr.Close() // ends the read
				said = <-c.swrkSaid
			}
			c.swrkStderr.Close()
			c.swrkStderr = nil
			if said != "" {
				c.swrkExit += ", stderr: " + said
			}
		}
		c.swrkCmd = nil
		runtime.UnlockOSThread()
	}
	return errors.Join(errs...)
}

// externalsToConfig moves opts.External into a CRIU config file, so the external
// list never counts against the RPC socket's per-message size limit (the kernel
// rejects a seqpacket message larger than sk_sndbuf-32, ~208 KiB by default). CRIU
// appends config-file externals to the RPC ones; keys its parser can't represent
// (it strips at '#', splits on whitespace) stay inline. Returns the file to remove.
func externalsToConfig(opts *criu.CriuOpts) (string, error) {
	return externalsToConfigInDir(opts, "", "")
}

func externalsToConfigInDir(opts *criu.CriuOpts, hostDir, wireDir string) (string, error) {
	if len(opts.External) == 0 {
		return "", nil
	}
	f, err := os.CreateTemp(hostDir, "cedana-criu-external-*.conf")
	if err != nil {
		return "", err
	}
	defer f.Close()

	var buf bytes.Buffer
	if prev := opts.GetConfigFile(); prev != "" {
		b, err := os.ReadFile(prev)
		if err != nil {
			return f.Name(), fmt.Errorf("read CRIU config file %s: %w", prev, err)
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
	if _, err := f.Write(buf.Bytes()); err != nil {
		return f.Name(), err
	}

	opts.External = inline
	cfgWirePath := f.Name()
	if wireDir != "" {
		cfgWirePath = filepath.Join(wireDir, filepath.Base(f.Name()))
	}
	opts.ConfigFile = proto.String(cfgWirePath)
	return f.Name(), nil
}

func configSafe(key string) bool {
	return key != "" &&
		!strings.ContainsAny(key, "#\"\\") &&
		!strings.ContainsFunc(key, unicode.IsSpace) &&
		!strings.ContainsFunc(key, unicode.IsControl)
}

// dedupe removes duplicate keys, keeping first-seen order. Adapters walk the whole
// process tree, so the same mount/file key shows up once per process.
func dedupe(keys []string) []string {
	seen := make(map[string]struct{}, len(keys))
	out := keys[:0]
	for _, k := range keys {
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

func (c *Criu) sendAndRecv(reqB []byte) (respB []byte, n int, oobB []byte, oobn int, err error) {
	cln := c.swrkSk

	// Try write a couple of times
	for range 5 {
		var wrote int
		wrote, _, err = cln.WriteMsgUnix(reqB, nil, nil)
		if err == nil && wrote == len(reqB) {
			break
		}
		if errors.Is(err, syscall.EMSGSIZE) {
			return nil, 0, nil, 0, fmt.Errorf("CRIU request (%d bytes) exceeds the socket send buffer: %w", len(reqB), err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		return nil, 0, nil, 0, err
	}

	// CRIU on restore will respond with profiling data
	// so allocate a larger buffer.
	// Profiling data will at max ~100 KB for a 1000
	// process tree, this should be more than enough.
	respB = make([]byte, 1*utils.MEBIBYTE)
	oobB = make([]byte, 4096)
	var flags int
	n, oobn, flags, _, err = cln.ReadMsgUnix(respB, oobB)
	if err != nil {
		return nil, 0, nil, 0, err
	}
	if flags&syscall.MSG_TRUNC != 0 {
		err = fmt.Errorf("MSG_TRUNC was returned, try providing a larger buffer")
	}

	return respB, n, oobB, oobn, err
}

func (c *Criu) doSwrk(
	ctx context.Context,
	reqType criu.CriuReqType,
	opts *criu.CriuOpts,
	nfy Notify,
	stdin io.Reader,
	stdout, stderr io.Writer,
	extraFiles ...*os.File,
) (*criu.CriuResp, error) {
	resp, err := c.doSwrkWithResp(ctx, reqType, opts, nfy, nil, stdin, stdout, stderr, extraFiles...)
	if err != nil {
		return nil, err
	}
	respType := resp.GetType()
	if respType != reqType {
		return nil, errors.New("unexpected CRIU RPC response")
	}

	return resp, nil
}

func (c *Criu) doSwrkWithResp(
	ctx context.Context,
	reqType criu.CriuReqType,
	opts *criu.CriuOpts,
	nfy Notify,
	features *criu.CriuFeatures,
	stdin io.Reader,
	stdout, stderr io.Writer,
	extraFiles ...*os.File,
) (resp *criu.CriuResp, retErr error) {
	wrapped := c.nsWrap != nil && isWrappedReqType(reqType)
	wireOpts := opts
	if wrapped && opts != nil {
		wireOpts = proto.CloneOf(opts)
	}

	req := criu.CriuReq{
		Type: &reqType,
		Opts: wireOpts,
	}

	if nfy != nil {
		opts.NotifyScripts = proto.Bool(true)
		if wireOpts != opts && wireOpts != nil {
			wireOpts.NotifyScripts = proto.Bool(true)
		}
	}

	if !utils.IsRootUser() && opts != nil {
		opts.Unprivileged = proto.Bool(true)
		if wireOpts != opts && wireOpts != nil {
			wireOpts.Unprivileged = proto.Bool(true)
		}
	}

	if features != nil {
		req.Features = features
	}

	err := c.prepareForReq(ctx, reqType, stdin, stdout, stderr, extraFiles...)
	if err != nil {
		return nil, err
	}

	defer func() {
		// append any cleanup errors to the returned error
		err := c.Cleanup()
		if err != nil {
			retErr = errors.Join(retErr, err)
		}
		if retErr != nil && c.swrkExit != "" {
			retErr = fmt.Errorf("%w (criu swrk: %s)", retErr, c.swrkExit)
		}
	}()

	if nfy != nil {
		err := nfy.Initialize(ctx, int32(c.swrkCmd.Process.Pid))
		if err != nil {
			return nil, fmt.Errorf("initialize failed: %w", err)
		}
		switch reqType {
		case criu.CriuReqType_RESTORE:
			err := nfy.InitializeRestore(ctx, opts)
			if err != nil {
				return nil, fmt.Errorf("initialize-restore failed: %w", err)
			}
			defer func() {
				err := nfy.FinalizeRestore(ctx, opts, retErr)
				if err != nil {
					retErr = errors.Join(retErr, err)
				}
			}()
		case criu.CriuReqType_DUMP:
			err := nfy.InitializeDump(ctx, opts)
			if err != nil {
				return nil, fmt.Errorf("initialize-dump failed: %w", err)
			}
			defer func() {
				err := nfy.FinalizeDump(ctx, opts, retErr)
				if err != nil {
					retErr = errors.Join(retErr, err)
				}
			}()
		}
	}

	if opts != nil {
		if wrapped {
			// Re-clone after InitializeDump/InitializeRestore so any opts mutations made
			// by notify callbacks (such as extra External entries) reach the wire request,
			// while keeping caller's opts.ImagesDir pointing at hostCkptDir.
			wireOpts = proto.CloneOf(opts)
			stageCkpt := filepath.Join(c.nsWrap.stageBase, "ckpt")
			wireOpts.ImagesDir = proto.String(stageCkpt)
			wireOpts.ImagesDirFd = proto.Int32(-1)
			if c.nsWrap.targetPIDOverride > 0 && (reqType == criu.CriuReqType_DUMP || reqType == criu.CriuReqType_PRE_DUMP) {
				wireOpts.Pid = proto.Int32(c.nsWrap.targetPIDOverride)
			}
			if reqType == criu.CriuReqType_RESTORE && c.nsWrap.hasPIDNs() {
				wireOpts.RstSibling = proto.Bool(false)
			}
			wireOpts.External = dedupe(wireOpts.External)
			cfgPath, err := externalsToConfigInDir(wireOpts, c.nsWrap.hostCkptDir, stageCkpt)
			if cfgPath != "" {
				defer os.Remove(cfgPath)
			}
			if err != nil {
				return nil, err
			}
			req.Opts = wireOpts
		} else {
			opts.External = dedupe(opts.External)
			cfgPath, err := externalsToConfig(opts)
			if cfgPath != "" {
				defer os.Remove(cfgPath)
			}
			if err != nil {
				return nil, err
			}
		}
	}

	for {
		// Notify replies (query-ext-files) carry only the post-seize delta,
		// so they stay inline.
		if req.Opts != nil {
			req.Opts.External = dedupe(req.Opts.External)
		}
		reqB, err := proto.Marshal(&req)
		if err != nil {
			return nil, err
		}

		respB, respS, oobB, oobn, err := c.sendAndRecv(reqB)
		if err != nil {
			return nil, err
		}

		resp = &criu.CriuResp{}
		err = proto.Unmarshal(respB[:respS], resp)
		if err != nil {
			return nil, err
		}

		if !resp.GetSuccess() {
			return resp, fmt.Errorf("operation failed (msg:%s err:%d)",
				resp.GetCrErrmsg(), resp.GetCrErrno())
		}

		respType := resp.GetType()
		if respType != criu.CriuReqType_NOTIFY {
			break
		}
		if nfy == nil {
			return resp, errors.New("unexpected notify")
		}

		notify := resp.GetNotify()

		// Only query-ext-files expects anything back other than an ack.
		var replyOpts *criu.CriuOpts

		switch notify.GetScript() {
		case "pre-dump":
			err = nfy.PreDump(ctx, opts)
		case "post-dump":
			err = nfy.PostDump(ctx, opts)
		case "pre-restore":
			err = nfy.PreRestore(ctx, opts)
		case "post-restore":
			err = nfy.PostRestore(ctx, notify.GetPid())
		case "network-lock":
			err = nfy.NetworkLock(ctx)
		case "network-unlock":
			err = nfy.NetworkUnlock(ctx)
		case "setup-namespaces":
			err = nfy.SetupNamespaces(ctx, notify.GetPid())
		case "post-setup-namespaces":
			err = nfy.PostSetupNamespaces(ctx)
		case "pre-resume":
			err = nfy.PreResume(ctx)
		case "post-resume":
			err = nfy.PostResume(ctx)
		case "skip-namespaces":
			err = nfy.SkipNamespaces(ctx, notify.GetPid())
		case "query-ext-files":
			var external []string
			external, err = nfy.QueryExtFiles(ctx)
			if err == nil {
				replyOpts = &criu.CriuOpts{
					// Required field, ignored by CRIU for this reply.
					ImagesDirFd: proto.Int32(-1),
					External:    external,
				}
			}
		case "orphan-pts-master":
			scm, err := syscall.ParseSocketControlMessage(oobB[:oobn])
			if err != nil {
				return nil, err
			}
			fds, err := syscall.ParseUnixRights(&scm[0])
			if err != nil {
				return nil, err
			}
			err = nfy.OrphanPtsMaster(ctx, int32(fds[0]))
		default:
			err = nil
		}

		if err != nil {
			c.failed = true
			return resp, err
		}

		req = criu.CriuReq{
			Type:          &respType,
			NotifySuccess: proto.Bool(true),
			Opts:          replyOpts,
		}
	}

	return resp, nil
}

// Dump dumps a process
func (c *Criu) Dump(
	ctx context.Context,
	opts *criu.CriuOpts,
	nfy Notify,
) (*criu.CriuDumpResp, error) {
	resp, err := c.doSwrk(ctx, criu.CriuReqType_DUMP, opts, nfy, nil, nil, nil)
	if err != nil {
		return nil, err
	}

	return resp.GetDump(), nil
}

// Restore restores a process
func (c *Criu) Restore(
	ctx context.Context,
	opts *criu.CriuOpts,
	nfy Notify,
	stdin io.Reader,
	stdout, stderr io.Writer,
	extraFiles ...*os.File,
) (*criu.CriuRestoreResp, error) {
	resp, err := c.doSwrk(ctx, criu.CriuReqType_RESTORE, opts, nfy, stdin, stdout, stderr, extraFiles...)
	if err != nil {
		return nil, err
	}

	return resp.GetRestore(), nil
}

// PreDump does a pre-dump
func (c *Criu) PreDump(ctx context.Context, opts *criu.CriuOpts, nfy Notify) error {
	_, err := c.doSwrk(ctx, criu.CriuReqType_PRE_DUMP, opts, nfy, nil, nil, nil)
	return err
}

// StartPageServer starts the page server
func (c *Criu) StartPageServer(ctx context.Context, opts *criu.CriuOpts) error {
	_, err := c.doSwrk(ctx, criu.CriuReqType_PAGE_SERVER, opts, nil, nil, nil, nil)
	return err
}

// StartPageServerChld starts the page server and returns PID and port
func (c *Criu) StartPageServerChld(ctx context.Context, opts *criu.CriuOpts) (int, int, error) {
	resp, err := c.doSwrkWithResp(ctx, criu.CriuReqType_PAGE_SERVER_CHLD, opts, nil, nil, nil, nil, nil)
	if err != nil {
		return 0, 0, err
	}

	return int(resp.GetPs().GetPid()), int(resp.GetPs().GetPort()), nil
}

// GetCriuVersion executes the VERSION RPC call and returns the version
// as an integer. Major * 10000 + Minor * 100 + SubLevel
func (c *Criu) GetCriuVersion(ctx context.Context) (int, error) {
	resp, err := c.doSwrkWithResp(ctx, criu.CriuReqType_VERSION, nil, nil, nil, nil, nil, nil)
	if err != nil {
		return 0, err
	}

	if resp.GetType() != criu.CriuReqType_VERSION {
		return 0, errors.New("unexpected CRIU RPC response")
	}

	version := resp.GetVersion().GetMajorNumber() * 10000
	version += resp.GetVersion().GetMinorNumber() * 100
	if resp.GetVersion().GetSublevel() != 0 {
		version += resp.GetVersion().GetSublevel()
	}

	if resp.GetVersion().GetGitid() != "" {
		// taken from runc: if it is a git release -> increase minor by 1
		version -= (version % 100)
		version += 100
	}

	return int(version), nil
}

// IsCriuAtLeast checks if the version is at least the same
// as the parameter version
func (c *Criu) IsCriuAtLeast(ctx context.Context, version int) (bool, error) {
	criuVersion, err := c.GetCriuVersion(ctx)
	if err != nil {
		return false, err
	}

	if criuVersion >= version {
		return true, nil
	}

	return false, nil
}

// Runs the criu check
func (c *Criu) Check(ctx context.Context, flags ...string) (string, error) {
	args := []string{"check"}
	args = append(args, flags...)

	if !utils.IsRootUser() {
		args = append(args, "--unprivileged")
	}

	cmd := exec.CommandContext(ctx, c.swrkPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Pdeathsig: syscall.SIGKILL, // kill even if server dies suddenly
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// criuEnv returns our environment with the system bin dirs first in PATH. CRIU runs tools like
// tar by name, and k3s starts shims with its own bin dir (BusyBox tar) ahead of /usr/bin.
func criuEnv() []string {
	path := "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	if p := os.Getenv("PATH"); p != "" {
		path += ":" + p
	}
	env := []string{path}
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "PATH=") {
			env = append(env, e)
		}
	}
	return env
}

// tailOf reads r to its end and returns the last of it
func tailOf(r io.Reader) string {
	const keep = 16 << 10
	var tail []byte
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		tail = append(tail, buf[:n]...)
		if len(tail) > keep {
			tail = tail[len(tail)-keep:]
		}
		if err != nil {
			break
		}
	}
	text := strings.TrimSpace(string(tail))
	if len(text) > 2048 {
		text = "..." + text[len(text)-2048:]
	}
	return text
}

package criu

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/rs/zerolog/log"
	"golang.org/x/sys/unix"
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
	// The descriptors of the current wrapped request, and the payload of the last wrapped
	// restore until the caller takes it
	wrap           *wrapFiles
	wrappedPayload *WrappedPayload
	// The state of the wrapper of a RESTORE (wrapRestoring, ...), and the channel that ends
	// the goroutine that watches the request context for it
	wrapState atomic.Int32
	wrapDone  chan struct{}
}

// States of the wrapper of a RESTORE. The request context decides its end until the
// restore has the host PID. After that only the payload decides it.
const (
	wrapRestoring int32 = iota
	wrapHasPayload
	wrapKilled
)

// endWrapWatch ends the goroutine that watches the request context for a wrapped restore.
func (c *Criu) endWrapWatch() {
	if c.wrapDone != nil {
		close(c.wrapDone)
		c.wrapDone = nil
	}
}

// wrapFiles holds the descriptors that a wrapped request gives to cedana-nsenter after
// the RPC socket. The numbers are those in cedana-nsenter and in CRIU.
type wrapFiles struct {
	ckptDir                  *os.File // O_PATH of hostCkptDir. cedana-nsenter replaces it with the staged tree
	conf                     *os.File // memfd for the CRIU configuration, sealed before the request
	reportR                  *os.File // read end of the host PID pipe, RESTORE only
	reportW                  *os.File
	ckptFD, confFD, reportFD int
}

func (c *Criu) openWrapFiles(reqType criu.CriuReqType, swrkFD int) (*wrapFiles, error) {
	w := &wrapFiles{ckptFD: swrkFD + 1, confFD: swrkFD + 2, reportFD: -1}
	dirFD, err := unix.Open(c.nsWrap.hostCkptDir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open checkpoint directory %s: %w", c.nsWrap.hostCkptDir, err)
	}
	w.ckptDir = os.NewFile(uintptr(dirFD), "cedana-ckpt-dir")
	confFD, err := unix.MemfdCreate("cedana-criu-conf", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		w.close()
		return nil, fmt.Errorf("memfd_create: %w", err)
	}
	w.conf = os.NewFile(uintptr(confFD), "cedana-criu-conf")
	if reqType == criu.CriuReqType_RESTORE {
		if w.reportR, w.reportW, err = os.Pipe(); err != nil {
			w.close()
			return nil, err
		}
		w.reportFD = swrkFD + 3
	}
	return w, nil
}

// extra gives the files in the order of their numbers, after the RPC socket.
func (w *wrapFiles) extra() []*os.File {
	out := []*os.File{w.ckptDir, w.conf}
	if w.reportW != nil {
		out = append(out, w.reportW)
	}
	return out
}

func (w *wrapFiles) env() []string {
	out := []string{
		fmt.Sprintf("CEDANA_NSENTER_CKPT_FD=%d", w.ckptFD),
		fmt.Sprintf("CEDANA_NSENTER_CONF_FD=%d", w.confFD),
	}
	if w.reportFD >= 0 {
		out = append(out, fmt.Sprintf("CEDANA_NSENTER_REPORT_FD=%d", w.reportFD))
	}
	return out
}

// closeChildCopies closes the files that only the child needs, once it has its copies.
func (w *wrapFiles) closeChildCopies() {
	if w == nil {
		return
	}
	for _, f := range []**os.File{&w.ckptDir, &w.reportW} {
		if *f != nil {
			(*f).Close()
			*f = nil
		}
	}
}

func (w *wrapFiles) close() {
	if w == nil {
		return
	}
	w.closeChildCopies()
	for _, f := range []**os.File{&w.conf, &w.reportR} {
		if *f != nil {
			(*f).Close()
			*f = nil
		}
	}
}

// WrappedPayload is the restored root task of a wrapped restore. Proc is cedana-nsenter,
// which is the parent of that task and exits with its status.
type WrappedPayload struct {
	HostPID int
	Proc    *os.Process
}

// TakeWrappedPayload gives the payload of the last wrapped restore 1 time, or nil.
func (c *Criu) TakeWrappedPayload() *WrappedPayload {
	p := c.wrappedPayload
	c.wrappedPayload = nil
	return p
}

// WRAPPED_REPORT_TIMEOUT is how long a restore waits for the host PID after the RPC response.
var WRAPPED_REPORT_TIMEOUT = 10 * time.Second

// readWrappedPayload runs after a successful wrapped RESTORE response. criu swrk exits after
// it answers, and cedana-nsenter then writes the host PID of the task that CRIU restored as
// its child.
func (c *Criu) readWrappedPayload() error {
	if err := c.wrap.reportR.SetReadDeadline(time.Now().Add(WRAPPED_REPORT_TIMEOUT)); err != nil {
		return err
	}
	line, err := bufio.NewReader(c.wrap.reportR).ReadString('\n')
	pid, perr := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || perr != nil || pid <= 1 {
		c.failed = true
		c.wrapState.Store(wrapKilled)
		_ = c.swrkCmd.Process.Kill()
		return fmt.Errorf("cedana-nsenter gave no host PID of the restored task in %s: %w",
			WRAPPED_REPORT_TIMEOUT, errors.Join(err, perr))
	}
	// From here on the request context does not end the wrapper: it is the parent of the
	// payload, and it lives until the payload ends.
	if !c.wrapState.CompareAndSwap(wrapRestoring, wrapHasPayload) {
		c.failed = true
		return fmt.Errorf("the request ended before cedana-nsenter gave the host PID")
	}
	c.wrappedPayload = &WrappedPayload{HostPID: pid, Proc: c.swrkCmd.Process}
	return nil
}

type nsWrapConfig struct {
	bin               string
	targetPID         int
	hostCkptDir       string
	stageBase         string
	namespaces        []string
	targetPIDOverride int32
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
	c.wrap.close()
	c.wrap = nil
	if c.nsWrap != nil && isWrappedReqType(reqType) {
		bin, args = c.nsWrap.swrkCommand(swrkFD)
		if c.wrap, err = c.openWrapFiles(reqType, swrkFD); err != nil {
			clnNet.Close()
			return err
		}
	}
	// The wrapper of a restore becomes the parent of the restored payload and must live as
	// long as it. A context watcher or a parent-death signal would kill it when the request
	// ends or when the thread that started it ends, and the payload has a parent-death
	// signal of its own, so it would die too.
	wrappedRestore := c.wrap != nil && reqType == criu.CriuReqType_RESTORE
	var cmd *exec.Cmd
	if wrappedRestore {
		cmd = exec.Command(bin, args...)
	} else {
		cmd = exec.CommandContext(ctx, bin, args...)
	}
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = criuEnv()
	if c.wrap != nil {
		cmd.Env = append(cmd.Env, c.wrap.env()...)
	}

	// Keep what swrk says for the error if it fails, when nobody else is listening. A pipe of
	// our own, as a writer would have exec copying in a goroutine that outlives Process.Wait.
	c.swrkStderr = nil
	var stderrW *os.File
	if stderr == nil {
		var err error
		c.swrkStderr, stderrW, err = os.Pipe()
		if err != nil {
			clnNet.Close()
			c.wrap.close()
			c.wrap = nil
			return err
		}
		cmd.Stderr = stderrW
	}
	cmd.ExtraFiles = append(extraFiles, srv)
	if c.wrap != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, c.wrap.extra()...)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{}
	if !wrappedRestore {
		cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL // kill even if server dies suddenly
	}

	// Pin this goroutine to its OS thread so that Pdeathsig does not
	// fire prematurely due to Go's M:N goroutine scheduling recycling
	// the thread that spawned swrk. Unlocked in Cleanup.
	runtime.LockOSThread()

	err = cmd.Start()
	if stderrW != nil {
		stderrW.Close() // the child has its copy
	}
	c.wrap.closeChildCopies()
	if err != nil {
		runtime.UnlockOSThread()
		clnNet.Close()
		c.wrap.close()
		c.wrap = nil
		if c.swrkStderr != nil {
			c.swrkStderr.Close()
			c.swrkStderr = nil
		}
		return err
	}

	c.swrkCmd = cmd
	c.swrkSk = clnNet.(*net.UnixConn)

	// Until the restore has the host PID of the payload, the end of the request ends the
	// wrapper. After that it does not.
	c.endWrapWatch()
	if wrappedRestore {
		c.wrapState.Store(wrapRestoring)
		c.wrapDone = make(chan struct{})
		go func(p *os.Process, done <-chan struct{}) {
			select {
			case <-ctx.Done():
				if c.wrapState.CompareAndSwap(wrapRestoring, wrapKilled) {
					_ = p.Kill()
				}
			case <-done:
			}
		}(cmd.Process, c.wrapDone)
	}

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
	// The watcher of a wrapped restore ends after the wait below, so that the end of the
	// request still ends a wrapper that gave no payload.
	defer c.endWrapWatch()
	if c.swrkCmd != nil {
		if err := c.swrkSk.Close(); err != nil {
			errs = append(errs, err)
		}
		c.swrkSk = nil
		if c.wrappedPayload != nil {
			// cedana-nsenter runs until the payload ends, and the restore handler waits
			// for it. Its stderr pipe stays open, and the reader goroutine ends at end of file.
			c.wrap.close()
			c.wrap = nil
			c.swrkCmd, c.swrkStderr = nil, nil
			runtime.UnlockOSThread()
			return errors.Join(errs...)
		}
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
	c.wrap.close()
	c.wrap = nil
	return errors.Join(errs...)
}

// externalsToConfig moves opts.External into a CRIU config file, so the external
// list never counts against the RPC socket's per-message size limit (the kernel
// rejects a seqpacket message larger than sk_sndbuf-32, ~208 KiB by default). CRIU
// appends config-file externals to the RPC ones; keys its parser can't represent
// (it strips at '#', splits on whitespace) stay inline. Returns the file to remove.
func externalsToConfig(opts *criu.CriuOpts) (string, error) {
	if len(opts.External) == 0 {
		return "", nil
	}
	f, err := os.CreateTemp("", "cedana-criu-external-*.conf")
	if err != nil {
		return "", err
	}
	defer f.Close()

	buf, err := externalsConfig(opts)
	if err != nil {
		return f.Name(), err
	}
	if _, err := f.Write(buf); err != nil {
		return f.Name(), err
	}
	opts.ConfigFile = proto.String(f.Name())
	return f.Name(), nil
}

// externalsToConfigFD writes the config-safe keys of opts.External into conf, seals it,
// and points opts.ConfigFile at the descriptor number that CRIU inherits. No directory
// entry exists for the configuration, so no process can replace it.
func externalsToConfigFD(opts *criu.CriuOpts, conf *os.File, wireFD int) error {
	if len(opts.External) == 0 {
		return nil
	}
	buf, err := externalsConfig(opts)
	if err != nil {
		return err
	}
	if _, err := conf.Write(buf); err != nil {
		return fmt.Errorf("write CRIU config memfd: %w", err)
	}
	seals := unix.F_SEAL_WRITE | unix.F_SEAL_GROW | unix.F_SEAL_SHRINK | unix.F_SEAL_SEAL
	if _, err := unix.FcntlInt(conf.Fd(), unix.F_ADD_SEALS, seals); err != nil {
		return fmt.Errorf("seal CRIU config memfd: %w", err)
	}
	opts.ConfigFile = proto.String(fmt.Sprintf("/proc/self/fd/%d", wireFD))
	return nil
}

// externalsConfig returns the CRIU configuration: the one opts.ConfigFile names, if any,
// then an "external" line for each config-safe key of opts.External. It leaves the keys
// that are not config-safe in opts.External.
func externalsConfig(opts *criu.CriuOpts) ([]byte, error) {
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
			// cedana-nsenter gives CRIU the staged checkpoint tree at this number, so no
			// path below the job-owned stage base names the images directory.
			wireOpts.ImagesDir = proto.String(fmt.Sprintf("/proc/self/fd/%d", c.wrap.ckptFD))
			wireOpts.ImagesDirFd = proto.Int32(-1)
			if c.nsWrap.targetPIDOverride > 0 && (reqType == criu.CriuReqType_DUMP || reqType == criu.CriuReqType_PRE_DUMP) {
				wireOpts.Pid = proto.Int32(c.nsWrap.targetPIDOverride)
			}
			wireOpts.External = dedupe(wireOpts.External)
			if err := externalsToConfigFD(wireOpts, c.wrap.conf, c.wrap.confFD); err != nil {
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
			if wrapped && respType == criu.CriuReqType_RESTORE {
				if err := c.readWrappedPayload(); err != nil {
					return resp, err
				}
			}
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

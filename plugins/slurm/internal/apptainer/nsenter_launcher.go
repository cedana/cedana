package apptainer

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

var (
	// nsenterReadyTimeout is how long a wrapped dump/pre-dump/restore waits for
	// cedana-nsenter to forward libcedana-root.so's readiness ACK ('R') before
	// sending the first CRIU RPC.
	nsenterReadyTimeout = 5 * time.Second
	// nsenterReportTimeout is how long a wrapped restore waits for the host PID
	// after the CRIU RPC response.
	nsenterReportTimeout = 10 * time.Second
	// nsenterTermGrace is how long pre-handoff cancel waits after SIGTERM before
	// escalating to SIGKILL on the wrapper's process group (-pgid).
	nsenterTermGrace = 2 * time.Second

	brokerOnce   sync.Once
	brokerCallFD = -1
)

func init() {
	// Claim CEDANA_NSENTER_BROKER_FD at package init and immediately mark it CLOEXEC
	// (and unset the env var) so LaunchHolder / apptainer / GPU children never inherit it.
	claimBrokerFD()
}

func claimBrokerFD() int {
	brokerOnce.Do(func() {
		raw := os.Getenv("CEDANA_NSENTER_BROKER_FD")
		if raw == "" {
			return
		}
		_ = os.Unsetenv("CEDANA_NSENTER_BROKER_FD")
		fd, err := strconv.Atoi(raw)
		if err != nil || fd < 3 {
			return
		}
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
			return
		}
		brokerCallFD = fd
	})
	return brokerCallFD
}

// nsenterLauncher is a pkg/criu.SwrkLauncher adapter that spawns criu swrk
// inside an Apptainer container's namespaces via cedana-slurm-task nsenter.
type nsenterLauncher struct {
	bin               string
	targetPID         int
	hostCkptDir       string
	stageBase         string
	namespaces        []string
	handledNamespaces []string
	targetPIDOverride int32
}

func newNsenterLauncher(
	bin string,
	targetPID int,
	hostCkptDir, stageBase string,
	namespaces []string,
	nsSpec *namespaceSpec,
) *nsenterLauncher {
	nsCopy := []string{"mnt"}
	if len(namespaces) > 0 {
		nsCopy = append([]string(nil), namespaces...)
	}
	handled := append([]string(nil), nsCopy...)
	if !slices.Contains(handled, "mnt") {
		handled = append(handled, "mnt")
	}
	if nsSpec != nil && (nsSpec.Fakeroot || nsSpec.UserNS) && !slices.Contains(handled, "user") {
		handled = append(handled, "user")
	}
	var override int32
	if nsSpec != nil && nsSpec.PID && nsSpec.ContainerRootPID > 0 {
		override = nsSpec.ContainerRootPID
	}
	return &nsenterLauncher{
		bin:               bin,
		targetPID:         targetPID,
		hostCkptDir:       hostCkptDir,
		stageBase:         stageBase,
		namespaces:        nsCopy,
		handledNamespaces: handled,
		targetPIDOverride: override,
	}
}

func (l *nsenterLauncher) EntersNamespace(nsName string) bool {
	return slices.Contains(l.handledNamespaces, nsName)
}

func (l *nsenterLauncher) nsCSV() string {
	if len(l.namespaces) == 0 {
		return "mnt"
	}
	return strings.Join(l.namespaces, ",")
}

func (l *nsenterLauncher) swrkCommand(swrkFD int) (string, []string) {
	args := []string{
		"nsenter",
		strconv.Itoa(l.targetPID),
		l.hostCkptDir,
		l.stageBase,
	}
	if csv := l.nsCSV(); csv != "" && csv != "mnt" {
		args = append(args, csv)
	}
	args = append(args, "--", "swrk", strconv.Itoa(swrkFD))
	return l.bin, args
}

func nsenterOpForReqType(reqType criu_proto.CriuReqType) (string, bool) {
	switch reqType {
	case criu_proto.CriuReqType_DUMP:
		return "dump", true
	case criu_proto.CriuReqType_PRE_DUMP:
		return "pre-dump", true
	case criu_proto.CriuReqType_RESTORE:
		return "restore", true
	default:
		return "", false
	}
}

func isWrappedReqType(reqType criu_proto.CriuReqType) bool {
	_, ok := nsenterOpForReqType(reqType)
	return ok
}

func (l *nsenterLauncher) Open(reqType criu_proto.CriuReqType, swrkFD int) (criu_client.SwrkSession, error) {
	op, ok := nsenterOpForReqType(reqType)
	if !ok {
		return nil, nil
	}
	s := &nsenterSession{
		launcher: l,
		reqType:  reqType,
		op:       op,
		swrkFD:   swrkFD,
		ckptFD:   swrkFD + 1,
		confFD:   swrkFD + 2,
		readyFD:  swrkFD + 3,
		reportFD: -1,
		brokerFD: -1,
	}
	dirFD, err := unix.Open(l.hostCkptDir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open checkpoint directory %s: %w", l.hostCkptDir, err)
	}
	s.ckptDir = os.NewFile(uintptr(dirFD), "cedana-ckpt-dir")
	confFD, err := unix.MemfdCreate("cedana-criu-conf", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("memfd_create: %w", err)
	}
	s.conf = os.NewFile(uintptr(confFD), "cedana-criu-conf")
	if s.readyR, s.readyW, err = os.Pipe(); err != nil {
		s.Close()
		return nil, fmt.Errorf("ready pipe: %w", err)
	}
	nextFD := swrkFD + 4
	if reqType == criu_proto.CriuReqType_RESTORE {
		if s.reportR, s.reportW, err = os.Pipe(); err != nil {
			s.Close()
			return nil, err
		}
		s.reportFD = nextFD
		nextFD++
	}
	if bfd := claimBrokerFD(); bfd >= 3 {
		dupFD, err := unix.FcntlInt(uintptr(bfd), unix.F_DUPFD_CLOEXEC, 3)
		if err != nil {
			s.Close()
			return nil, fmt.Errorf("dup nsenter broker fd %d: %w", bfd, err)
		}
		s.brokerCall = os.NewFile(uintptr(dupFD), "cedana-nsenter-broker")
		s.brokerFD = nextFD
	}
	return s, nil
}

// States of a wrapped cedana-nsenter invocation. The request context decides its end
// until handoff (for RESTORE, when the host PID is received) or completion (Close).
const (
	wrapActive int32 = iota
	wrapHasPayload
	wrapKilled
)

type nsenterSession struct {
	launcher                                    *nsenterLauncher
	reqType                                     criu_proto.CriuReqType
	op                                          string
	swrkFD                                      int
	ckptDir                                     *os.File // O_PATH of hostCkptDir; cedana-nsenter replaces with staged tree
	conf                                        *os.File // memfd for CRIU configuration, sealed before RPC send
	readyR                                      *os.File // read end of libcedana-root.so readiness ACK pipe
	readyW                                      *os.File
	reportR                                     *os.File // read end of host PID pipe, RESTORE only
	reportW                                     *os.File
	brokerCall                                  *os.File // dup of CEDANA_NSENTER_BROKER_FD when brokered
	ckptFD, confFD, readyFD, reportFD, brokerFD int

	proc      *os.Process
	wrapState atomic.Int32
	wrapDone  chan struct{}
}

func (s *nsenterSession) Command() criu_client.SwrkCommand {
	bin, args := s.launcher.swrkCommand(s.swrkFD)
	env := []string{
		fmt.Sprintf("CEDANA_NSENTER_CKPT_FD=%d", s.ckptFD),
		fmt.Sprintf("CEDANA_NSENTER_CONF_FD=%d", s.confFD),
		fmt.Sprintf("CEDANA_NSENTER_READY_FD=%d", s.readyFD),
		fmt.Sprintf("CEDANA_NSENTER_OP=%s", s.op),
	}
	extra := []*os.File{s.ckptDir, s.conf, s.readyW}
	if s.reportFD >= 0 {
		env = append(env, fmt.Sprintf("CEDANA_NSENTER_REPORT_FD=%d", s.reportFD))
		extra = append(extra, s.reportW)
	}
	if s.brokerFD >= 0 && s.brokerCall != nil {
		env = append(env, fmt.Sprintf("CEDANA_NSENTER_BROKER_FD=%d", s.brokerFD))
		extra = append(extra, s.brokerCall)
	}
	// Setpgid places cedana-nsenter in its own process group for pre-handoff SIGKILL
	// escalation (-pgid). CustomCancel delegates ctx cancellation to OnStarted's
	// SIGTERM-first terminateWrapper for DUMP, PRE_DUMP, and RESTORE so nsenter's
	// subreaper handler runs unstage() before SIGKILL escalation.
	return criu_client.SwrkCommand{
		Bin:          bin,
		Args:         args,
		Env:          env,
		ExtraFiles:   extra,
		Detached:     s.reqType == criu_proto.CriuReqType_RESTORE,
		CustomCancel: true,
		Setpgid:      true,
	}
}

func (s *nsenterSession) closeChildCopies() {
	for _, f := range []**os.File{&s.ckptDir, &s.readyW, &s.reportW, &s.brokerCall} {
		if *f != nil {
			(*f).Close()
			*f = nil
		}
	}
}

// terminateWrapper sends SIGTERM to cedana-nsenter first so its subreaper handler can
// recursively kill CRIU, unstage /dev/shm/.cedana-*, and kill any resumed session-leader
// payload tree, then escalates to SIGKILL on the wrapper's process group (-pgid) after
// nsenterTermGrace.
func terminateWrapper(p *os.Process) {
	if p == nil || p.Pid <= 1 {
		return
	}
	_ = p.Signal(syscall.SIGTERM)
	deadline := time.Now().Add(nsenterTermGrace)
	for time.Now().Before(deadline) {
		var ws syscall.WaitStatus
		wpid, err := syscall.Wait4(p.Pid, &ws, syscall.WNOHANG, nil)
		if wpid == p.Pid || errors.Is(err, syscall.ECHILD) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(-p.Pid, syscall.SIGKILL)
	_ = p.Kill()
	var ws syscall.WaitStatus
	_, _ = syscall.Wait4(p.Pid, &ws, syscall.WNOHANG, nil)
}

func (s *nsenterSession) OnStarted(ctx context.Context, proc *os.Process) {
	s.closeChildCopies()
	s.proc = proc
	s.wrapState.Store(wrapActive)
	s.wrapDone = make(chan struct{})
	go func(p *os.Process, done <-chan struct{}) {
		select {
		case <-ctx.Done():
			if s.wrapState.CompareAndSwap(wrapActive, wrapKilled) {
				terminateWrapper(p)
			}
		case <-done:
		}
	}(proc, s.wrapDone)
}

// WaitReady implements criu_client.SwrkReadyWaiter. It blocks until cedana-nsenter
// forwards the 'R' readiness byte from libcedana-root.so's constructor (bounded by
// nsenterReadyTimeout and ctx.Done()). If the pipe closes without 'R' or times out,
// the wrapper is terminated and an error is returned before any CRIU RPC is sent.
func (s *nsenterSession) WaitReady(ctx context.Context) error {
	if s.readyR == nil {
		return nil
	}
	defer func() {
		if s.readyR != nil {
			s.readyR.Close()
			s.readyR = nil
		}
	}()

	deadline := time.Now().Add(nsenterReadyTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = s.readyR.SetReadDeadline(deadline)

	type readRes struct {
		b   byte
		n   int
		err error
	}
	ch := make(chan readRes, 1)
	go func(r *os.File) {
		var buf [1]byte
		n, err := r.Read(buf[:])
		ch <- readRes{b: buf[0], n: n, err: err}
	}(s.readyR)

	select {
	case <-ctx.Done():
		_ = s.readyR.SetReadDeadline(time.Now())
		if s.wrapState.CompareAndSwap(wrapActive, wrapKilled) {
			terminateWrapper(s.proc)
		}
		<-ch
		return fmt.Errorf("cedana-nsenter startup readiness cancelled: %w", ctx.Err())
	case res := <-ch:
		if res.err != nil || res.n != 1 || res.b != 'R' {
			if s.wrapState.CompareAndSwap(wrapActive, wrapKilled) {
				terminateWrapper(s.proc)
			}
			if res.err != nil {
				return fmt.Errorf("cedana-nsenter failed startup readiness barrier (libcedana-root.so ACK): %w", res.err)
			}
			return fmt.Errorf("cedana-nsenter failed startup readiness barrier: unexpected byte %q", res.b)
		}
		return nil
	}
}

func (s *nsenterSession) PrepareOpts(opts *criu_proto.CriuOpts) (*criu_proto.CriuOpts, error) {
	// Re-clone after InitializeDump/InitializeRestore so notify-added externals reach
	// the wire request while caller's opts.ImagesDir stays pointing at hostCkptDir.
	wireOpts := proto.CloneOf(opts)
	wireOpts.ImagesDir = proto.String(fmt.Sprintf("/proc/self/fd/%d", s.ckptFD))
	wireOpts.ImagesDirFd = proto.Int32(-1)
	if s.launcher.targetPIDOverride > 0 &&
		(s.reqType == criu_proto.CriuReqType_DUMP || s.reqType == criu_proto.CriuReqType_PRE_DUMP) {
		wireOpts.Pid = proto.Int32(s.launcher.targetPIDOverride)
	}
	if err := externalsToConfigFD(wireOpts, s.conf, s.confFD); err != nil {
		return nil, err
	}
	return wireOpts, nil
}

func (s *nsenterSession) OnResponse(resp *criu_proto.CriuResp) (*criu_client.RestoredProcess, error) {
	if resp.GetType() != criu_proto.CriuReqType_RESTORE {
		return nil, nil
	}
	if err := s.reportR.SetReadDeadline(time.Now().Add(nsenterReportTimeout)); err != nil {
		return nil, err
	}
	line, err := bufio.NewReader(s.reportR).ReadString('\n')
	if s.wrapState.Load() == wrapKilled {
		return nil, fmt.Errorf("the request ended before cedana-nsenter gave the host PID")
	}
	pid, perr := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || perr != nil || pid <= 1 {
		if s.wrapState.CompareAndSwap(wrapActive, wrapKilled) {
			terminateWrapper(s.proc)
		}
		return nil, fmt.Errorf("cedana-nsenter gave no host PID of the restored task in %s: %w",
			nsenterReportTimeout, errors.Join(err, perr))
	}
	if !s.wrapState.CompareAndSwap(wrapActive, wrapHasPayload) {
		return nil, fmt.Errorf("the request ended before cedana-nsenter gave the host PID")
	}
	return &criu_client.RestoredProcess{HostPID: pid, Waiter: s.proc}, nil
}

// HostPID implements criu_client.SwrkPIDTranslator. With "pid" in the namespace list, criu
// swrk runs in the PID namespace of the target (the holder at restore): a PID in its notify
// messages is the task's PID there, which is the last NSpid field.
func (s *nsenterSession) HostPID(pid int32) (int32, error) {
	if pid <= 0 || !slices.Contains(s.launcher.namespaces, "pid") {
		return pid, nil
	}
	if s.launcher.targetPID <= 0 || s.launcher.targetPID > math.MaxInt32 {
		return 0, fmt.Errorf("invalid target PID %d", s.launcher.targetPID)
	}
	host, err := hostPIDInNamespace(uint32(s.launcher.targetPID), pid)
	if err != nil {
		return 0, err
	}
	return int32(host), nil
}

func (s *nsenterSession) Close() {
	if s.wrapDone != nil {
		close(s.wrapDone)
		s.wrapDone = nil
	}
	s.closeChildCopies()
	for _, f := range []**os.File{&s.conf, &s.readyR, &s.reportR} {
		if *f != nil {
			(*f).Close()
			*f = nil
		}
	}
}

// externalsToConfigFD writes config-safe keys of opts.External into conf, seals it,
// and points opts.ConfigFile at the descriptor CRIU inherits.
func externalsToConfigFD(opts *criu_proto.CriuOpts, conf *os.File, wireFD int) error {
	if len(opts.External) == 0 {
		return nil
	}
	buf, err := criu_client.ExternalsConfig(opts)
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

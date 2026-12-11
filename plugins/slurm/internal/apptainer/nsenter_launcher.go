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
	"sync/atomic"
	"time"

	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

// nsenterReportTimeout is how long a wrapped restore waits for the host PID
// after the CRIU RPC response.
var nsenterReportTimeout = 10 * time.Second

// nsenterLauncher is a pkg/criu.SwrkLauncher adapter that spawns criu swrk
// inside an Apptainer container's namespaces via cedana-nsenter.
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

func isWrappedReqType(reqType criu_proto.CriuReqType) bool {
	switch reqType {
	case criu_proto.CriuReqType_DUMP, criu_proto.CriuReqType_RESTORE, criu_proto.CriuReqType_PRE_DUMP:
		return true
	default:
		return false
	}
}

func (l *nsenterLauncher) Open(reqType criu_proto.CriuReqType, swrkFD int) (criu_client.SwrkSession, error) {
	if !isWrappedReqType(reqType) {
		return nil, nil
	}
	s := &nsenterSession{
		launcher: l,
		reqType:  reqType,
		swrkFD:   swrkFD,
		ckptFD:   swrkFD + 1,
		confFD:   swrkFD + 2,
		reportFD: -1,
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
	if reqType == criu_proto.CriuReqType_RESTORE {
		if s.reportR, s.reportW, err = os.Pipe(); err != nil {
			s.Close()
			return nil, err
		}
		s.reportFD = swrkFD + 3
	}
	return s, nil
}

// States of the wrapper of a RESTORE. The request context decides its end until the
// restore has the host PID. After that only the payload decides it.
const (
	wrapRestoring int32 = iota
	wrapHasPayload
	wrapKilled
)

type nsenterSession struct {
	launcher                 *nsenterLauncher
	reqType                  criu_proto.CriuReqType
	swrkFD                   int
	ckptDir                  *os.File // O_PATH of hostCkptDir; cedana-nsenter replaces with staged tree
	conf                     *os.File // memfd for CRIU configuration, sealed before RPC send
	reportR                  *os.File // read end of host PID pipe, RESTORE only
	reportW                  *os.File
	ckptFD, confFD, reportFD int

	proc      *os.Process
	wrapState atomic.Int32
	wrapDone  chan struct{}
}

func (s *nsenterSession) Command() criu_client.SwrkCommand {
	bin, args := s.launcher.swrkCommand(s.swrkFD)
	env := []string{
		fmt.Sprintf("CEDANA_NSENTER_CKPT_FD=%d", s.ckptFD),
		fmt.Sprintf("CEDANA_NSENTER_CONF_FD=%d", s.confFD),
	}
	extra := []*os.File{s.ckptDir, s.conf}
	if s.reportFD >= 0 {
		env = append(env, fmt.Sprintf("CEDANA_NSENTER_REPORT_FD=%d", s.reportFD))
		extra = append(extra, s.reportW)
	}
	// The wrapper of a restore becomes the parent of the restored payload and must outlive
	// the request context and parent thread once the host PID is reported.
	return criu_client.SwrkCommand{
		Bin:        bin,
		Args:       args,
		Env:        env,
		ExtraFiles: extra,
		Detached:   s.reqType == criu_proto.CriuReqType_RESTORE,
	}
}

func (s *nsenterSession) closeChildCopies() {
	for _, f := range []**os.File{&s.ckptDir, &s.reportW} {
		if *f != nil {
			(*f).Close()
			*f = nil
		}
	}
}

func (s *nsenterSession) OnStarted(ctx context.Context, proc *os.Process) {
	s.closeChildCopies()
	s.proc = proc
	if s.reqType != criu_proto.CriuReqType_RESTORE {
		return
	}
	s.wrapState.Store(wrapRestoring)
	s.wrapDone = make(chan struct{})
	go func(p *os.Process, done <-chan struct{}) {
		select {
		case <-ctx.Done():
			if s.wrapState.CompareAndSwap(wrapRestoring, wrapKilled) {
				_ = p.Kill()
			}
		case <-done:
		}
	}(proc, s.wrapDone)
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
	pid, perr := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || perr != nil || pid <= 1 {
		s.wrapState.Store(wrapKilled)
		_ = s.proc.Kill()
		return nil, fmt.Errorf("cedana-nsenter gave no host PID of the restored task in %s: %w",
			nsenterReportTimeout, errors.Join(err, perr))
	}
	if !s.wrapState.CompareAndSwap(wrapRestoring, wrapHasPayload) {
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
	for _, f := range []**os.File{&s.conf, &s.reportR} {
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

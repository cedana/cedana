package criu

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/types"
	"google.golang.org/protobuf/proto"
)

// TestMain lets the test binary act as criu swrk (for VERSION) and as a detached restore
// launcher (for RESTORE) when CEDANA_TEST_FAKE_CRIU is set.
func TestMain(m *testing.M) {
	if os.Getenv("CEDANA_TEST_FAKE_CRIU") != "" {
		os.Exit(fakeCriu())
	}
	os.Exit(m.Run())
}

func fakeCriu() int {
	args := os.Args[1:]
	i := slices.Index(args, "swrk")
	if i < 0 || i+1 >= len(args) {
		return 2
	}
	fd, _ := strconv.Atoi(args[i+1])
	conn, err := net.FileConn(os.NewFile(uintptr(fd), "srv"))
	if err != nil {
		return 3
	}
	uc := conn.(*net.UnixConn)
	buf := make([]byte, 1<<20)
	n, _, _, _, err := uc.ReadMsgUnix(buf, nil)
	if err != nil {
		return 4
	}
	req := &criu_proto.CriuReq{}
	if err := proto.Unmarshal(buf[:n], req); err != nil {
		return 5
	}
	t := req.GetType()
	resp := &criu_proto.CriuResp{Type: &t, Success: proto.Bool(true)}
	var child *os.Process
	switch t {
	case criu_proto.CriuReqType_VERSION:
		resp.Version = &criu_proto.CriuVersion{MajorNumber: proto.Int32(4), MinorNumber: proto.Int32(3)}
	case criu_proto.CriuReqType_RESTORE:
		p, err := os.StartProcess("/bin/sh", []string{"sh", "-c", "sleep 0.3; exit 7"}, &os.ProcAttr{})
		if err != nil {
			return 6
		}
		child = p
		resp.Restore = &criu_proto.CriuRestoreResp{Pid: proto.Int32(30)}
	}
	out, _ := proto.Marshal(resp)
	if _, _, err := uc.WriteMsgUnix(out, nil, nil); err != nil {
		return 7
	}
	uc.Close()
	if child == nil {
		return 0
	}
	rfd, _ := strconv.Atoi(os.Getenv("CEDANA_TEST_REPORT_FD"))
	f := os.NewFile(uintptr(rfd), "report")
	fmt.Fprintf(f, "%d\n", child.Pid)
	f.Close()
	st, err := child.Wait()
	if err != nil {
		return 8
	}
	return st.ExitCode()
}

type testDetachedLauncher struct{ bin string }

func (l testDetachedLauncher) EntersNamespace(ns string) bool { return ns == "mnt" }
func (l testDetachedLauncher) Open(reqType criu_proto.CriuReqType, swrkFD int) (criu_client.SwrkSession, error) {
	if reqType != criu_proto.CriuReqType_RESTORE {
		return nil, nil
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	return &testDetachedSession{bin: l.bin, swrkFD: swrkFD, reportFD: swrkFD + 1, r: r, w: w}, nil
}

type testDetachedSession struct {
	bin              string
	swrkFD, reportFD int
	r, w             *os.File
	proc             *os.Process
}

func (s *testDetachedSession) Command() criu_client.SwrkCommand {
	return criu_client.SwrkCommand{
		Bin:        s.bin,
		Args:       []string{"--", "swrk", strconv.Itoa(s.swrkFD)},
		Env:        []string{fmt.Sprintf("CEDANA_TEST_REPORT_FD=%d", s.reportFD)},
		ExtraFiles: []*os.File{s.w},
		Detached:   true,
	}
}
func (s *testDetachedSession) OnStarted(_ context.Context, proc *os.Process) {
	s.proc = proc
	if s.w != nil {
		s.w.Close()
		s.w = nil
	}
}
func (s *testDetachedSession) PrepareOpts(opts *criu_proto.CriuOpts) (*criu_proto.CriuOpts, error) {
	return proto.CloneOf(opts), nil
}
func (s *testDetachedSession) OnResponse(_ *criu_proto.CriuResp) (*criu_client.RestoredProcess, error) {
	line, err := bufio.NewReader(s.r).ReadString('\n')
	if err != nil {
		return nil, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		return nil, err
	}
	return &criu_client.RestoredProcess{HostPID: pid, Waiter: s.proc}, nil
}
func (s *testDetachedSession) Close() {
	if s.w != nil {
		s.w.Close()
		s.w = nil
	}
	if s.r != nil {
		s.r.Close()
		s.r = nil
	}
}

// T26 and T32: the restore handler reports the host PID of a launcher-managed restore and
// sends the launcher's exit status on the exit code channel, also when the request context
// ends after the handler returned.
func TestRestoreReportsWrappedPayload(t *testing.T) {
	t.Setenv("CEDANA_TEST_FAKE_CRIU", "1")
	ckpt := t.TempDir()
	c := criu_client.MakeCriu()
	c.SetCriuPath(os.Args[0])
	c.SetLauncher(testDetachedLauncher{bin: os.Args[0]})
	opts := types.Opts{CRIU: c, CRIUCallback: &criu_client.NotifyCallbackMulti{}, WG: &sync.WaitGroup{}}
	resp := &daemon.RestoreResp{}
	req := &daemon.RestoreReq{Criu: &criu_proto.CriuOpts{ImagesDir: proto.String(ckpt), RstSibling: proto.Bool(true)}}

	ctx, cancel := context.WithCancel(context.Background())
	code, err := Restore(ctx, opts, resp, req)
	cancel()
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if resp.PID == 30 || resp.PID == 0 {
		t.Fatalf("resp.PID = %d, want the host PID reported by the launcher", resp.PID)
	}
	if _, err := os.Stat(fmt.Sprintf("/proc/%d", resp.PID)); err != nil {
		t.Fatalf("reported PID %d is not a live host process: %v", resp.PID, err)
	}
	select {
	case ec := <-code():
		if ec != 7 {
			t.Fatalf("exit code %d, want 7", ec)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no exit code")
	}
	opts.WG.Wait()
}

package apptainer

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

// TestMain lets the test binary act as cedana-nsenter for wrapped-request tests.
func TestMain(m *testing.M) {
	if mode := os.Getenv("CEDANA_TEST_FAKE_NSENTER"); mode != "" {
		os.Exit(fakeNsenter(mode))
	}
	os.Exit(m.Run())
}

type nsenterRecord struct {
	Args        []string
	Env         map[string]string
	ImagesDir   string
	Root        string
	ConfigFile  string
	Config      string
	Seals       int
	External    []string
	RstSibling  bool
	CkptFDPath  string
	RootFDPath  string
	ReqType     string
	ExtraConfig []string
	PgidEqPid   bool
}

func fakeNsenter(mode string) int {
	args := os.Args[1:]
	sep := slices.Index(args, "--")
	if sep < 0 || len(args) < sep+3 || args[sep+1] != "swrk" {
		return 2
	}
	swrkFD, _ := strconv.Atoi(args[sep+2])
	rec := nsenterRecord{Args: args, Env: map[string]string{}}
	for _, k := range []string{
		"CEDANA_NSENTER_CKPT_FD",
		"CEDANA_NSENTER_CONF_FD",
		"CEDANA_NSENTER_READY_FD",
		"CEDANA_NSENTER_OP",
		"CEDANA_NSENTER_REPORT_FD",
	} {
		rec.Env[k] = os.Getenv(k)
	}
	// Package init() claims CEDANA_NSENTER_BROKER_FD, marks it CLOEXEC, and unsets the env var.
	if brokerCallFD >= 3 {
		rec.Env["CEDANA_NSENTER_BROKER_FD"] = strconv.Itoa(brokerCallFD)
	} else {
		rec.Env["CEDANA_NSENTER_BROKER_FD"] = os.Getenv("CEDANA_NSENTER_BROKER_FD")
	}
	pgid, _ := unix.Getpgid(0)
	rec.PgidEqPid = (pgid == os.Getpid())

	if rfdStr := os.Getenv("CEDANA_NSENTER_READY_FD"); rfdStr != "" {
		rfd, _ := strconv.Atoi(rfdStr)
		rf := os.NewFile(uintptr(rfd), "ready")
		if mode == "no-ack" {
			// Simulate unloadable libcedana-root.so: close ready pipe without writing 'R',
			// then verify no CRIU RPC arrives on swrkFD before exiting.
			rf.Close()
			conn, err := net.FileConn(os.NewFile(uintptr(swrkFD), "srv"))
			if err == nil {
				_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
				buf := make([]byte, 64)
				if n, _, _, _, rerr := conn.(*net.UnixConn).ReadMsgUnix(buf, nil); rerr == nil && n > 0 {
					_ = os.WriteFile(os.Getenv("CEDANA_TEST_RPC_MARKER"), []byte("rpc"), 0o600)
				}
				conn.Close()
			}
			return 1
		}
		if mode == "slow-ack" {
			time.Sleep(2 * time.Second)
			rf.Close()
			return 1
		}
		_, _ = rf.Write([]byte{'R'})
		rf.Close()
	}

	if mode == "slow-dump" {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM)
		conn, err := net.FileConn(os.NewFile(uintptr(swrkFD), "srv"))
		if err != nil {
			return 3
		}
		buf := make([]byte, 1<<20)
		_, _, _, _, _ = conn.(*net.UnixConn).ReadMsgUnix(buf, nil)
		select {
		case <-sigCh:
			if m := os.Getenv("CEDANA_TEST_TERM_MARKER"); m != "" {
				_ = os.WriteFile(m, []byte("term\n"), 0o600)
			}
			conn.Close()
			return 0
		case <-time.After(5 * time.Second):
			conn.Close()
			return 9
		}
	}

	conn, err := net.FileConn(os.NewFile(uintptr(swrkFD), "srv"))
	if err != nil {
		return 3
	}
	buf := make([]byte, 1<<20)
	n, _, _, _, err := conn.(*net.UnixConn).ReadMsgUnix(buf, nil)
	if err != nil {
		return 4
	}
	req := &criu_proto.CriuReq{}
	if err := proto.Unmarshal(buf[:n], req); err != nil {
		return 5
	}
	rec.ReqType = req.GetType().String()
	o := req.GetOpts()
	rec.ImagesDir, rec.Root, rec.ConfigFile, rec.External, rec.RstSibling = o.GetImagesDir(), o.GetRoot(), o.GetConfigFile(), o.External, o.GetRstSibling()
	if cfg := os.Getenv("CEDANA_NSENTER_CONF_FD"); cfg != "" {
		fd, _ := strconv.Atoi(cfg)
		rec.Seals, _ = unix.FcntlInt(uintptr(fd), unix.F_GET_SEALS, 0)
	}
	if rec.ConfigFile != "" {
		b, _ := os.ReadFile(rec.ConfigFile)
		rec.Config = string(b)
	}
	if ck := os.Getenv("CEDANA_NSENTER_CKPT_FD"); ck != "" {
		rec.CkptFDPath, _ = os.Readlink("/proc/self/fd/" + ck)
		rec.ExtraConfig, _ = filepath.Glob(filepath.Join(rec.CkptFDPath, "cedana-criu-external-*.conf"))
	}
	if b, err := json.Marshal(rec); err == nil {
		_ = os.WriteFile(os.Getenv("CEDANA_TEST_RECORD"), b, 0o600)
	}

	t := req.GetType()
	resp := &criu_proto.CriuResp{Type: &t, Success: proto.Bool(true)}
	var child *os.Process
	if t == criu_proto.CriuReqType_RESTORE {
		script := "sleep 0.3; exit 7"
		if os.Getenv("CEDANA_TEST_RELEASE") != "" {
			script = `read x < "$CEDANA_TEST_RELEASE"; exit 7`
		}
		p, err := os.StartProcess("/bin/sh", []string{"sh", "-c", script}, &os.ProcAttr{})
		if err != nil {
			return 6
		}
		child = p
		resp.Restore = &criu_proto.CriuRestoreResp{Pid: proto.Int32(int32(p.Pid))}
	} else {
		resp.Dump = &criu_proto.CriuDumpResp{}
	}
	out, _ := proto.Marshal(resp)
	if _, _, err := conn.(*net.UnixConn).WriteMsgUnix(out, nil, nil); err != nil {
		return 7
	}
	conn.Close()
	if child == nil {
		return 0
	}
	if mode != "silent" {
		fd, _ := strconv.Atoi(os.Getenv("CEDANA_NSENTER_REPORT_FD"))
		f := os.NewFile(uintptr(fd), "report")
		fmt.Fprintf(f, "%d\n", child.Pid)
		f.Close()
	}
	st, err := child.Wait()
	if err != nil {
		return 8
	}
	return st.ExitCode()
}

func fakeWrapped(t *testing.T, mode string, namespaces ...string) (*criu_client.Criu, string, string) {
	t.Helper()
	t.Setenv("CEDANA_TEST_FAKE_NSENTER", mode)
	record := filepath.Join(t.TempDir(), "record.json")
	t.Setenv("CEDANA_TEST_RECORD", record)
	ckpt := t.TempDir()
	c := criu_client.MakeCriu()
	if len(namespaces) == 0 {
		namespaces = []string{"mnt"}
	}
	c.SetLauncher(newNsenterLauncher(os.Args[0], 1234, ckpt, "/dev/shm/.cedana-700-teststage", namespaces, nil))
	return c, ckpt, record
}

func readNsenterRecord(t *testing.T, path string) nsenterRecord {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the fake cedana-nsenter wrote no record: %v", err)
	}
	var r nsenterRecord
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestNsenterLauncherCommandAndReqTypes(t *testing.T) {
	l := newNsenterLauncher("/usr/libexec/cedana/cedana-slurm-task", 1234, "/host/ckpt", "/dev/shm/.cedana-7-abc", []string{"mnt"}, nil)
	bin, args := l.swrkCommand(3)
	if bin != "/usr/libexec/cedana/cedana-slurm-task" {
		t.Fatalf("bin=%q", bin)
	}
	wantPhase1 := []string{"nsenter", "1234", "/host/ckpt", "/dev/shm/.cedana-7-abc", "--", "swrk", "3"}
	if !slices.Equal(args, wantPhase1) {
		t.Fatalf("phase1 args=%v want %v", args, wantPhase1)
	}

	nsSpec := &namespaceSpec{PID: true, ContainerRootPID: 30, Fakeroot: true}
	l2 := newNsenterLauncher("/usr/libexec/cedana/cedana-slurm-task", 1234, "/host/ckpt", "/dev/shm/.cedana-7-abc", []string{"user", "net", "ipc", "uts", "pid", "mnt"}, nsSpec)
	if l2.targetPIDOverride != 30 {
		t.Fatalf("targetPIDOverride=%d want 30", l2.targetPIDOverride)
	}
	if !l2.EntersNamespace("mnt") || !l2.EntersNamespace("pid") || !l2.EntersNamespace("user") {
		t.Fatal("expected launcher to report entered namespaces")
	}
	_, args = l2.swrkCommand(4)
	wantPhase2 := []string{"nsenter", "1234", "/host/ckpt", "/dev/shm/.cedana-7-abc", "user,net,ipc,uts,pid,mnt", "--", "swrk", "4"}
	if !slices.Equal(args, wantPhase2) {
		t.Fatalf("phase2 args=%v want %v", args, wantPhase2)
	}
	if isWrappedReqType(criu_proto.CriuReqType_VERSION) {
		t.Fatal("VERSION must not be wrapped by cedana-nsenter")
	}
	if !isWrappedReqType(criu_proto.CriuReqType_DUMP) || !isWrappedReqType(criu_proto.CriuReqType_PRE_DUMP) || !isWrappedReqType(criu_proto.CriuReqType_RESTORE) {
		t.Fatal("DUMP, PRE_DUMP, and RESTORE must be wrapped")
	}
}

func TestNsenterLauncherForwardsBrokerFD(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	origFD := brokerCallFD
	brokerCallFD = int(r.Fd())
	defer func() { brokerCallFD = origFD }()

	c, ckpt, record := fakeWrapped(t, "dump")
	opts := &criu_proto.CriuOpts{ImagesDir: proto.String(ckpt)}
	if _, err := c.Dump(context.Background(), opts, nil); err != nil {
		t.Fatalf("Dump with broker fd: %v", err)
	}
	rec := readNsenterRecord(t, record)
	if rec.Env["CEDANA_NSENTER_BROKER_FD"] != "7" {
		t.Fatalf("CEDANA_NSENTER_BROKER_FD=%q, want 7 (env=%v)", rec.Env["CEDANA_NSENTER_BROKER_FD"], rec.Env)
	}
}

func TestWrappedDumpUsesDescriptors(t *testing.T) {
	c, ckpt, record := fakeWrapped(t, "dump")
	opts := &criu_proto.CriuOpts{
		ImagesDir: proto.String(ckpt),
		External:  []string{"mnt[/scratch]:scratch", "mnt[/has space]:x", "mnt[/scratch]:scratch"},
	}
	if _, err := c.Dump(context.Background(), opts, nil); err != nil {
		t.Fatalf("Dump: %v", err)
	}
	r := readNsenterRecord(t, record)
	if r.Env["CEDANA_NSENTER_CKPT_FD"] != "4" ||
		r.Env["CEDANA_NSENTER_CONF_FD"] != "5" ||
		r.Env["CEDANA_NSENTER_READY_FD"] != "6" ||
		r.Env["CEDANA_NSENTER_OP"] != "dump" ||
		r.Env["CEDANA_NSENTER_REPORT_FD"] != "" {
		t.Fatalf("env %v", r.Env)
	}
	if r.ImagesDir != "/proc/self/fd/4" || r.ConfigFile != "/proc/self/fd/5" || r.Root != "" {
		t.Fatalf("ImagesDir=%q ConfigFile=%q Root=%q", r.ImagesDir, r.ConfigFile, r.Root)
	}
	if !r.PgidEqPid {
		t.Fatalf("expected cedana-nsenter to run with Setpgid=true (pgid == pid)")
	}
	if r.CkptFDPath != ckpt {
		t.Fatalf("descriptor 4 is %q, want %q", r.CkptFDPath, ckpt)
	}
	want := unix.F_SEAL_WRITE | unix.F_SEAL_GROW | unix.F_SEAL_SHRINK | unix.F_SEAL_SEAL
	if r.Seals&want != want {
		t.Fatalf("seals %#x, want %#x", r.Seals, want)
	}
	if r.Config != "external mnt[/scratch]:scratch\n" || !slices.Equal(r.External, []string{"mnt[/has space]:x"}) {
		t.Fatalf("config %q, inline %v", r.Config, r.External)
	}
	if len(r.ExtraConfig) != 0 {
		t.Fatalf("configuration files in the images directory: %v", r.ExtraConfig)
	}
	if opts.GetImagesDir() != ckpt || opts.GetRoot() != "" {
		t.Fatalf("the caller's opts mutated: ImagesDir=%q Root=%q", opts.GetImagesDir(), opts.GetRoot())
	}
}

func TestWrappedRestoreReturnsThePayload(t *testing.T) {
	c, ckpt, record := fakeWrapped(t, "restore")
	release := filepath.Join(t.TempDir(), "release")
	if err := unix.Mkfifo(release, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CEDANA_TEST_RELEASE", release)
	opts := &criu_proto.CriuOpts{ImagesDir: proto.String(ckpt), RstSibling: proto.Bool(true)}
	resp, err := c.Restore(context.Background(), opts, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	r := readNsenterRecord(t, record)
	if r.Env["CEDANA_NSENTER_READY_FD"] != "6" ||
		r.Env["CEDANA_NSENTER_OP"] != "restore" ||
		r.Env["CEDANA_NSENTER_REPORT_FD"] != "7" ||
		r.Root != "" ||
		!r.RstSibling || !r.PgidEqPid {
		t.Fatalf("env %v Root=%q RstSibling=%v PgidEqPid=%v", r.Env, r.Root, r.RstSibling, r.PgidEqPid)
	}
	pid, proc := c.RestoredProcess(resp)
	if int(pid) != int(resp.GetPid()) || proc == nil {
		t.Fatalf("pid=%d proc=%v response PID %d", pid, proc, resp.GetPid())
	}
	if err := unix.Kill(int(pid), 0); err != nil {
		t.Fatalf("the payload ended before Restore returned: %v", err)
	}
	w, err := os.OpenFile(release, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	st, err := proc.Wait()
	if err != nil || st.ExitCode() != 7 {
		t.Fatalf("cedana-nsenter exit %v %v, want 7", st, err)
	}
}

func TestWrappedRestoreOutlivesTheRequestContext(t *testing.T) {
	c, ckpt, _ := fakeWrapped(t, "restore")
	opts := &criu_proto.CriuOpts{ImagesDir: proto.String(ckpt), RstSibling: proto.Bool(true)}
	ctx, cancel := context.WithCancel(context.Background())
	resp, err := c.Restore(ctx, opts, nil, nil, nil, nil)
	if err != nil {
		cancel()
		t.Fatalf("Restore: %v", err)
	}
	_, proc := c.RestoredProcess(resp)
	cancel()
	time.Sleep(50 * time.Millisecond)
	st, err := proc.Wait()
	if err != nil || st.ExitCode() != 7 {
		t.Fatalf("cedana-nsenter ended with %v %v after context ended, want exit 7", st, err)
	}
}

func TestWrappedRestoreContextEndsBeforeReport(t *testing.T) {
	orig := nsenterReportTimeout
	nsenterReportTimeout = 10 * time.Second
	defer func() { nsenterReportTimeout = orig }()
	c, ckpt, _ := fakeWrapped(t, "silent")
	opts := &criu_proto.CriuOpts{ImagesDir: proto.String(ckpt), RstSibling: proto.Bool(true)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err := c.Restore(ctx, opts, nil, nil, nil, nil)
	if err == nil {
		t.Fatal("Restore passed without a host PID")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("Restore waited %s after the request ended", time.Since(start))
	}
	if !strings.Contains(err.Error(), "killed") && !strings.Contains(err.Error(), "request ended") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestWrappedRestoreWithoutReportFails(t *testing.T) {
	orig := nsenterReportTimeout
	nsenterReportTimeout = 200 * time.Millisecond
	defer func() { nsenterReportTimeout = orig }()
	c, ckpt, _ := fakeWrapped(t, "silent")
	opts := &criu_proto.CriuOpts{ImagesDir: proto.String(ckpt), RstSibling: proto.Bool(true)}
	_, err := c.Restore(context.Background(), opts, nil, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "gave no host PID") {
		t.Fatalf("got %v", err)
	}
}

func TestExternalsToConfigFD(t *testing.T) {
	fd, err := unix.MemfdCreate("t", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		t.Fatal(err)
	}
	conf := os.NewFile(uintptr(fd), "conf")
	defer conf.Close()
	opts := &criu_proto.CriuOpts{External: []string{"mnt[/scratch]:scratch", "net[1234]:extNet"}}
	if err := externalsToConfigFD(opts, conf, 9); err != nil {
		t.Fatal(err)
	}
	if opts.GetConfigFile() != "/proc/self/fd/9" || len(opts.External) != 0 {
		t.Fatalf("ConfigFile=%q External=%v", opts.GetConfigFile(), opts.External)
	}
	if _, err := conf.Write([]byte("x")); err == nil {
		t.Fatal("the sealed memfd accepted a write")
	}
	b, _ := os.ReadFile(fmt.Sprintf("/proc/self/fd/%d", conf.Fd()))
	if string(b) != "external mnt[/scratch]:scratch\nexternal net[1234]:extNet\n" {
		t.Fatalf("config %q", b)
	}
	empty := &criu_proto.CriuOpts{ConfigFile: proto.String("/keep/me")}
	if err := externalsToConfigFD(empty, conf, 9); err != nil || empty.GetConfigFile() != "/keep/me" {
		t.Fatalf("no externals: cfg=%q err=%v", empty.GetConfigFile(), err)
	}
}

func TestWrappedPIDNamespaceRestoreKeepsRstSibling(t *testing.T) {
	c, ckpt, record := fakeWrapped(t, "restore", "pid", "mnt")
	opts := &criu_proto.CriuOpts{ImagesDir: proto.String(ckpt), RstSibling: proto.Bool(true)}
	resp, err := c.Restore(context.Background(), opts, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	r := readNsenterRecord(t, record)
	if !r.RstSibling || !slices.Contains(r.Args, "pid,mnt") {
		t.Fatalf("RstSibling %v args %v", r.RstSibling, r.Args)
	}
	pid, proc := c.RestoredProcess(resp)
	if pid <= 1 || proc == nil {
		t.Fatalf("pid=%d proc=%v", pid, proc)
	}
	_, _ = proc.Wait()
}

// With --pid, criu swrk runs in the holder's PID namespace, so a notify PID is the task's PID
// there. HostPID gives the host PID of the task in the holder's namespace with that last
// NSpid field, and leaves the PID alone when the launcher does not enter "pid".
func TestNsenterSessionHostPID(t *testing.T) {
	origProc := procRoot
	defer func() { procRoot = origProc }()
	procRoot = t.TempDir()
	uid := uint32(os.Getuid())
	writeTask := func(pid uint32, nspid string, pidNs string) {
		t.Helper()
		dir := setupFakeProc(t, procRoot, pid, 1, "task", uid)
		st := fmt.Sprintf("Uid:\t%d\t%d\t%d\t%d\nNSpid:\t%s\n", uid, uid, uid, uid, nspid)
		if err := os.WriteFile(filepath.Join(dir, "status"), []byte(st), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(pidNs, filepath.Join(dir, "ns", "pid")); err != nil {
			t.Fatal(err)
		}
	}
	writeTask(5000, "5000\t1", "pid:[4026532100]")    // holder-pause, PID 1 in the container
	writeTask(5003, "5003\t3", "pid:[4026532100]")    // the restored payload, PID 3 there
	writeTask(7003, "7003\t3", "pid:[4026532200]")    // PID 3 of another container
	writeTask(5100, "5100\t9\t3", "pid:[4026532300]") // PID 3 of a namespace nested below

	withPID := &nsenterSession{launcher: &nsenterLauncher{targetPID: 5000, namespaces: []string{"mnt", "pid"}}}
	if got, err := withPID.HostPID(3); err != nil || got != 5003 {
		t.Fatalf("HostPID(3)=%d err=%v, want 5003", got, err)
	}
	if _, err := withPID.HostPID(42); err == nil {
		t.Fatal("HostPID of a PID with no task in the namespace must fail")
	}
	withoutPID := &nsenterSession{launcher: &nsenterLauncher{targetPID: 5000, namespaces: []string{"mnt"}}}
	if got, err := withoutPID.HostPID(5003); err != nil || got != 5003 {
		t.Fatalf("without pid ns: HostPID=%d err=%v, want 5003 unchanged", got, err)
	}
	var _ criu_client.SwrkPIDTranslator = withPID
}

func TestTerminateWrapperSendsTermThenEscalatesToKillPgid(t *testing.T) {
	origGrace := nsenterTermGrace
	nsenterTermGrace = 150 * time.Millisecond
	defer func() { nsenterTermGrace = origGrace }()

	// Case 1: process handles SIGTERM cleanly before escalation.
	termMarker := filepath.Join(t.TempDir(), "got-term")
	cmd1 := exec.Command("/bin/sh", "-c", fmt.Sprintf("trap 'echo term > %q; exit 0' TERM; while true; do sleep 0.05; done", termMarker))
	cmd1.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd1.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	terminateWrapper(cmd1.Process)
	b, err := os.ReadFile(termMarker)
	if err != nil || strings.TrimSpace(string(b)) != "term" {
		t.Fatalf("expected SIGTERM handler to run before escalation; file=%q err=%v", string(b), err)
	}

	// Case 2: process ignores SIGTERM and spawns a child in its process group ->
	// terminateWrapper escalates to SIGKILL -pgid, killing both parent and child.
	childPIDFile := filepath.Join(t.TempDir(), "child.pid")
	cmd2 := exec.Command("/bin/sh", "-c", fmt.Sprintf("trap '' TERM; sleep 60 & echo $! > %q; wait", childPIDFile))
	cmd2.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd2.Start(); err != nil {
		t.Fatal(err)
	}
	var childPID int
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(childPIDFile); err == nil {
			if p, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && p > 1 {
				childPID = p
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPID == 0 {
		_ = syscall.Kill(-cmd2.Process.Pid, syscall.SIGKILL)
		t.Fatal("background child did not record PID")
	}
	terminateWrapper(cmd2.Process)
	// In container CI jobs PID 1 may not reap orphaned children, so a SIGKILL'd child can
	// remain as a zombie ('Z') for which kill(pid, 0) still returns 0. Treat ESRCH or zombie
	// state as terminated.
	childDead := func(pid int) bool {
		if err := syscall.Kill(pid, 0); err != nil {
			return true
		}
		if st, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)); err == nil {
			for line := range strings.SplitSeq(string(st), "\n") {
				if strings.HasPrefix(line, "State:") && strings.Contains(line, "Z") {
					return true
				}
			}
		}
		return false
	}
	deadDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadDeadline) && !childDead(childPID) {
		time.Sleep(20 * time.Millisecond)
	}
	if !childDead(childPID) {
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		t.Fatalf("background child %d survived SIGKILL -pgid escalation", childPID)
	}
}

// T8: If libcedana-root.so fails to load and CEDANA_NSENTER_READY_FD closes without 'R'
// (or times out), Dump fails before any CRIU RPC is sent.
func TestWrappedDumpReadyBarrierBlocksRPCs(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "rpc-marker")
	t.Setenv("CEDANA_TEST_RPC_MARKER", marker)
	c, ckpt, _ := fakeWrapped(t, "no-ack")
	opts := &criu_proto.CriuOpts{ImagesDir: proto.String(ckpt)}
	_, err := c.Dump(context.Background(), opts, nil)
	if err == nil || !strings.Contains(err.Error(), "startup readiness barrier") {
		t.Fatalf("expected startup readiness barrier error, got %v", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("CRIU RPC reached child despite missing ACK (marker %s exists)", marker)
	}

	origTimeout := nsenterReadyTimeout
	nsenterReadyTimeout = 150 * time.Millisecond
	defer func() { nsenterReadyTimeout = origTimeout }()
	c2, ckpt2, _ := fakeWrapped(t, "slow-ack")
	start := time.Now()
	_, err = c2.Dump(context.Background(), &criu_proto.CriuOpts{ImagesDir: proto.String(ckpt2)}, nil)
	if err == nil || !strings.Contains(err.Error(), "startup readiness barrier") {
		t.Fatalf("expected readiness timeout error, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("readiness timeout took too long: %s", time.Since(start))
	}
}

// T8: Cancelling a wrapped DUMP sends SIGTERM first (so cedana-nsenter can run unstage())
// rather than immediate SIGKILL from exec.CommandContext.
func TestWrappedDumpCancelSendsTermFirst(t *testing.T) {
	termMarker := filepath.Join(t.TempDir(), "dump-got-term")
	t.Setenv("CEDANA_TEST_TERM_MARKER", termMarker)
	c, ckpt, _ := fakeWrapped(t, "slow-dump")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(120*time.Millisecond, cancel)
	_, err := c.Dump(ctx, &criu_proto.CriuOpts{ImagesDir: proto.String(ckpt)}, nil)
	if err == nil {
		t.Fatal("expected cancelled slow dump to return error")
	}
	b, rerr := os.ReadFile(termMarker)
	if rerr != nil || strings.TrimSpace(string(b)) != "term" {
		t.Fatalf("expected wrapped dump cancel to deliver SIGTERM first; file=%q err=%v", string(b), rerr)
	}
}

package criu

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

// TestMain lets the test binary act as cedana-nsenter for the wrapped-request tests: the
// wrapper is os.Args[0], and CEDANA_TEST_FAKE_NSENTER selects the behavior.
func TestMain(m *testing.M) {
	if mode := os.Getenv("CEDANA_TEST_FAKE_NSENTER"); mode != "" {
		os.Exit(fakeNsenter(mode))
	}
	os.Exit(m.Run())
}

// nsenterRecord is what the fake cedana-nsenter saw.
type nsenterRecord struct {
	Args        []string
	Env         map[string]string
	ImagesDir   string
	ConfigFile  string
	Config      string
	Seals       int
	External    []string
	RstSibling  bool
	CkptFDPath  string
	ReqType     string
	ExtraConfig []string
}

// fakeNsenter answers 1 request as criu swrk does, records it, and then behaves as
// cedana-nsenter after criu exits: on a restore it starts a child, writes the child's PID
// to the report descriptor (unless mode is "silent"), waits for it, and exits with its status.
func fakeNsenter(mode string) int {
	args := os.Args[1:]
	sep := slices.Index(args, "--")
	if sep < 0 || len(args) < sep+3 || args[sep+1] != "swrk" {
		return 2
	}
	swrkFD, _ := strconv.Atoi(args[sep+2])
	rec := nsenterRecord{Args: args, Env: map[string]string{}}
	for _, k := range []string{"CEDANA_NSENTER_CKPT_FD", "CEDANA_NSENTER_CONF_FD", "CEDANA_NSENTER_REPORT_FD"} {
		rec.Env[k] = os.Getenv(k)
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
	req := &criu.CriuReq{}
	if err := proto.Unmarshal(buf[:n], req); err != nil {
		return 5
	}
	rec.ReqType = req.GetType().String()
	o := req.GetOpts()
	rec.ImagesDir, rec.ConfigFile, rec.External, rec.RstSibling = o.GetImagesDir(), o.GetConfigFile(), o.External, o.GetRstSibling()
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
	resp := &criu.CriuResp{Type: &t, Success: proto.Bool(true)}
	var child *os.Process
	if t == criu.CriuReqType_RESTORE {
		// With CEDANA_TEST_RELEASE the child lives until the test opens that FIFO for writing.
		script := "sleep 0.3; exit 7"
		if os.Getenv("CEDANA_TEST_RELEASE") != "" {
			script = `read x < "$CEDANA_TEST_RELEASE"; exit 7`
		}
		p, err := os.StartProcess("/bin/sh", []string{"sh", "-c", script}, &os.ProcAttr{})
		if err != nil {
			return 6
		}
		child = p
		resp.Restore = &criu.CriuRestoreResp{Pid: proto.Int32(int32(p.Pid))}
	} else {
		resp.Dump = &criu.CriuDumpResp{}
	}
	out, _ := proto.Marshal(resp)
	if _, _, err := conn.(*net.UnixConn).WriteMsgUnix(out, nil, nil); err != nil {
		return 7
	}
	conn.Close() // criu swrk exits after it answers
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

func fakeWrapped(t *testing.T, mode string, namespaces ...string) (*Criu, string, string) {
	t.Helper()
	t.Setenv("CEDANA_TEST_FAKE_NSENTER", mode)
	record := filepath.Join(t.TempDir(), "record.json")
	t.Setenv("CEDANA_TEST_RECORD", record)
	ckpt := t.TempDir()
	c := MakeCriu()
	if len(namespaces) == 0 {
		namespaces = []string{"mnt"}
	}
	c.SetNamespaceWrapper(os.Args[0], 1234, ckpt, "/dev/shm/.cedana-abc", namespaces)
	return c, ckpt, record
}

func readRecord(t *testing.T, path string) nsenterRecord {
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

func TestNsWrapCommandAndReqTypes(t *testing.T) {
	c := MakeCriu()
	c.SetMountNamespaceWrapper("/usr/libexec/cedana/cedana-nsenter", 1234, "/host/ckpt", "/dev/shm/.cedana-abc")

	bin, args := c.nsWrap.swrkCommand(3)
	if bin != "/usr/libexec/cedana/cedana-nsenter" {
		t.Fatalf("bin=%q", bin)
	}
	wantPhase1 := []string{"1234", "/host/ckpt", "/dev/shm/.cedana-abc", "--", "swrk", "3"}
	if !slices.Equal(args, wantPhase1) {
		t.Fatalf("phase1 args=%v want %v", args, wantPhase1)
	}

	c.SetNamespaceWrapper("/usr/libexec/cedana/cedana-nsenter", 1234, "/host/ckpt", "/dev/shm/.cedana-abc", []string{"user", "net", "ipc", "uts", "pid", "mnt"})
	c.SetTargetPIDOverride(30)
	if c.nsWrap.targetPIDOverride != 30 {
		t.Fatalf("targetPIDOverride=%d want 30", c.nsWrap.targetPIDOverride)
	}
	_, args = c.nsWrap.swrkCommand(4)
	wantPhase2 := []string{"1234", "/host/ckpt", "/dev/shm/.cedana-abc", "user,net,ipc,uts,pid,mnt", "--", "swrk", "4"}
	if !slices.Equal(args, wantPhase2) {
		t.Fatalf("phase2 args=%v want %v", args, wantPhase2)
	}

	if isWrappedReqType(criu.CriuReqType_VERSION) {
		t.Fatal("VERSION must not be wrapped by cedana-nsenter")
	}
	if !isWrappedReqType(criu.CriuReqType_DUMP) || !isWrappedReqType(criu.CriuReqType_RESTORE) {
		t.Fatal("DUMP and RESTORE must be wrapped")
	}
}

// T6 and T24: a wrapped dump gives cedana-nsenter the checkpoint directory and a sealed
// configuration memfd as descriptors, ImagesDir and ConfigFile name those descriptors, and
// the images directory gets no configuration file.
func TestWrappedDumpUsesDescriptors(t *testing.T) {
	c, ckpt, record := fakeWrapped(t, "dump")
	opts := &criu.CriuOpts{
		ImagesDir: proto.String(ckpt),
		External:  []string{"mnt[/scratch]:scratch", "mnt[/has space]:x", "mnt[/scratch]:scratch"},
	}
	if _, err := c.Dump(context.Background(), opts, nil); err != nil {
		t.Fatalf("Dump: %v", err)
	}
	r := readRecord(t, record)
	// The RPC socket is fd 3, so the checkpoint directory is 4 and the configuration 5.
	if r.Env["CEDANA_NSENTER_CKPT_FD"] != "4" || r.Env["CEDANA_NSENTER_CONF_FD"] != "5" || r.Env["CEDANA_NSENTER_REPORT_FD"] != "" {
		t.Fatalf("env %v", r.Env)
	}
	if r.ImagesDir != "/proc/self/fd/4" || r.ConfigFile != "/proc/self/fd/5" {
		t.Fatalf("ImagesDir=%q ConfigFile=%q", r.ImagesDir, r.ConfigFile)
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
	if opts.GetImagesDir() != ckpt {
		t.Fatalf("the caller's ImagesDir changed to %q", opts.GetImagesDir())
	}
	if p := c.TakeWrappedPayload(); p != nil {
		t.Fatalf("a dump has no payload, got %+v", p)
	}
}

// T25: a wrapped restore keeps RstSibling true, reads the host PID from the report pipe,
// and returns cedana-nsenter, which exits with the status of the payload, before it exits.
func TestWrappedRestoreReturnsThePayload(t *testing.T) {
	c, ckpt, record := fakeWrapped(t, "restore")
	// The payload lives until the test releases it, so "Restore returns before the payload
	// ends" does not depend on 2 times.
	release := filepath.Join(t.TempDir(), "release")
	if err := unix.Mkfifo(release, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CEDANA_TEST_RELEASE", release)
	opts := &criu.CriuOpts{ImagesDir: proto.String(ckpt), RstSibling: proto.Bool(true)}
	resp, err := c.Restore(context.Background(), opts, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	r := readRecord(t, record)
	if r.Env["CEDANA_NSENTER_REPORT_FD"] != "6" || !r.RstSibling {
		t.Fatalf("env %v RstSibling %v", r.Env, r.RstSibling)
	}
	p := c.TakeWrappedPayload()
	if p == nil || p.HostPID != int(resp.GetPid()) || p.Proc == nil {
		t.Fatalf("payload %+v, response PID %d", p, resp.GetPid())
	}
	if c.TakeWrappedPayload() != nil {
		t.Fatal("TakeWrappedPayload gives the payload 1 time")
	}
	if err := unix.Kill(p.HostPID, 0); err != nil {
		t.Fatalf("the payload ended before Restore returned: %v", err)
	}
	w, err := os.OpenFile(release, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	w.Close() // the read of the payload gets end of file
	st, err := p.Proc.Wait()
	if err != nil || st.ExitCode() != 7 {
		t.Fatalf("cedana-nsenter exit %v %v, want 7", st, err)
	}
}

// T32: the end of the request context after Restore returned does not end cedana-nsenter,
// which is the parent of the payload.
func TestWrappedRestoreOutlivesTheRequestContext(t *testing.T) {
	c, ckpt, _ := fakeWrapped(t, "restore")
	opts := &criu.CriuOpts{ImagesDir: proto.String(ckpt), RstSibling: proto.Bool(true)}
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := c.Restore(ctx, opts, nil, nil, nil, nil); err != nil {
		cancel()
		t.Fatalf("Restore: %v", err)
	}
	p := c.TakeWrappedPayload()
	if p == nil {
		cancel()
		t.Fatal("no payload")
	}
	cancel()                          // the restore handler does this when the request ends
	time.Sleep(50 * time.Millisecond) // a context watcher would kill the wrapper now
	st, err := p.Proc.Wait()
	if err != nil || st.ExitCode() != 7 {
		t.Fatalf("cedana-nsenter ended with %v %v after the request context ended, want exit 7", st, err)
	}
}

// T32: a request context that ends before cedana-nsenter gave the host PID kills it.
func TestWrappedRestoreContextEndsBeforeReport(t *testing.T) {
	orig := WRAPPED_REPORT_TIMEOUT
	WRAPPED_REPORT_TIMEOUT = 10 * time.Second
	defer func() { WRAPPED_REPORT_TIMEOUT = orig }()
	c, ckpt, _ := fakeWrapped(t, "silent")
	opts := &criu.CriuOpts{ImagesDir: proto.String(ckpt), RstSibling: proto.Bool(true)}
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
	if c.TakeWrappedPayload() != nil {
		t.Fatal("a failed restore has no payload")
	}
	if !strings.Contains(c.swrkExit, "killed") {
		t.Fatalf("cedana-nsenter was not killed: %q (%v)", c.swrkExit, err)
	}
}

// T25: a wrapped restore fails when cedana-nsenter gives no host PID in time.
func TestWrappedRestoreWithoutReportFails(t *testing.T) {
	orig := WRAPPED_REPORT_TIMEOUT
	WRAPPED_REPORT_TIMEOUT = 200 * time.Millisecond
	defer func() { WRAPPED_REPORT_TIMEOUT = orig }()
	c, ckpt, _ := fakeWrapped(t, "silent")
	opts := &criu.CriuOpts{ImagesDir: proto.String(ckpt), RstSibling: proto.Bool(true)}
	_, err := c.Restore(context.Background(), opts, nil, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "gave no host PID") {
		t.Fatalf("got %v", err)
	}
	if c.TakeWrappedPayload() != nil {
		t.Fatal("a failed restore has no payload")
	}
}

func TestExternalsToConfigFD(t *testing.T) {
	fd, err := unix.MemfdCreate("t", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		t.Fatal(err)
	}
	conf := os.NewFile(uintptr(fd), "conf")
	defer conf.Close()
	opts := &criu.CriuOpts{External: []string{"mnt[/scratch]:scratch", "net[1234]:extNet"}}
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
	empty := &criu.CriuOpts{ConfigFile: proto.String("/keep/me")}
	if err := externalsToConfigFD(empty, conf, 9); err != nil || empty.GetConfigFile() != "/keep/me" {
		t.Fatalf("no externals: cfg=%q err=%v", empty.GetConfigFile(), err)
	}
}

// T11: a wrapped restore with a PID namespace keeps RstSibling true, so CRIU restores the
// root task as a child of cedana-nsenter, which reports its host PID.
func TestWrappedPIDNamespaceRestoreKeepsRstSibling(t *testing.T) {
	c, ckpt, record := fakeWrapped(t, "restore", "pid", "mnt")
	opts := &criu.CriuOpts{ImagesDir: proto.String(ckpt), RstSibling: proto.Bool(true)}
	if _, err := c.Restore(context.Background(), opts, nil, nil, nil, nil); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	r := readRecord(t, record)
	if !r.RstSibling || !slices.Contains(r.Args, "pid,mnt") {
		t.Fatalf("RstSibling %v args %v", r.RstSibling, r.Args)
	}
	p := c.TakeWrappedPayload()
	if p == nil || p.HostPID <= 1 {
		t.Fatalf("payload %+v", p)
	}
	_, _ = p.Proc.Wait()
}

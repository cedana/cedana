package credentials

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	slurmpb "buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/slurm"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/types"
	"golang.org/x/sys/unix"
)

// notDumpableEnv makes the test binary a task for T33: with "1" it is not dumpable.
const notDumpableEnv = "CEDANA_TEST_NOT_DUMPABLE"

func TestMain(m *testing.M) {
	if v := os.Getenv(notDumpableEnv); v != "" {
		if v == "1" {
			if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
				os.Exit(3)
			}
		}
		os.Stdout.WriteString("ready\n")
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// T33: checkSeizedTree refuses a real task of the job UID that called
// prctl(PR_SET_DUMPABLE, 0), and accepts the same task when it is dumpable. The kernel gives
// /proc/<pid>/status of the first task to root and keeps the owner of the directory.
func TestCheckSeizedTreeRealTaskThatIsNotDumpable(t *testing.T) {
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	asJobUser := uid == 0
	testBin := os.Args[0]
	if asJobUser {
		uid, gid = 1001, 1001 // a root job has no rule: the task gets the UID of a job user
		// Go places test binaries in a 0700 /tmp/go-build* directory owned by root, which
		// UID 1001 cannot traverse. Copy the test binary to a world-traversable dir.
		dir, err := os.MkdirTemp("/var/tmp", "cred-test-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(os.Args[0])
		if err != nil {
			t.Fatal(err)
		}
		testBin = filepath.Join(dir, "credentials.test")
		if err := os.WriteFile(testBin, raw, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	start := func(notDumpable string) uint32 {
		t.Helper()
		cmd := exec.Command(testBin)
		cmd.Env = append(os.Environ(), notDumpableEnv+"="+notDumpable)
		if asJobUser {
			cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid}}
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatalf("start the test binary as UID %d: %v", uid, err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		line := make([]byte, 6)
		if n, _ := out.Read(line); string(line[:n]) != "ready\n" {
			t.Fatalf("the task did not start: %q", line[:n])
		}
		return uint32(cmd.Process.Pid)
	}
	if err := checkSeizedTree(start("0"), uid, gid); err != nil {
		t.Fatalf("a dumpable task of the job user: %v", err)
	}
	err := checkSeizedTree(start("1"), uid, gid)
	if err == nil || !strings.Contains(err.Error(), "is not dumpable") {
		t.Fatalf("a task that is not dumpable: err = %v, want a refusal", err)
	}
}

// testJobIDs gives the UID and GID of the job for the fake /proc trees. A root job has no
// rule, so a root test (the unit job of CI) uses UID 1001 and gives the fake entries to it.
func testJobIDs() (uint32, uint32) {
	if os.Getuid() == 0 {
		return 1001, 1001
	}
	return uint32(os.Getuid()), uint32(os.Getgid())
}

// fakeTask writes /proc/<pid>/{status,task/<pid>/children} below root.
func fakeTask(t *testing.T, root string, pid int, uid, capPrm string, children ...int) {
	t.Helper()
	jobUID, jobGID := testJobIDs()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(filepath.Join(dir, "task", strconv.Itoa(pid)), 0o755); err != nil {
		t.Fatal(err)
	}
	g := strconv.Itoa(int(jobGID))
	st := fmt.Sprintf("Uid:\t%s\t%s\t%s\t%s\nGid:\t%s\t%s\t%s\t%s\nCapPrm:\t%s\nCapEff:\t%s\nCapAmb:\t0000000000000000\n",
		uid, uid, uid, uid, g, g, g, g, capPrm, capPrm)
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte(st), 0o644); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() == 0 {
		// The kernel gives status to the UID of a dumpable task.
		if err := os.Chown(filepath.Join(dir, "status"), int(jobUID), int(jobGID)); err != nil {
			t.Fatal(err)
		}
	}
	var kids []string
	for _, c := range children {
		kids = append(kids, strconv.Itoa(c))
	}
	if err := os.WriteFile(filepath.Join(dir, "task", strconv.Itoa(pid), "children"), []byte(strings.Join(kids, " ")), 0o644); err != nil {
		t.Fatal(err)
	}
}

// T27: checkSeizedTree refuses a task with another UID, a capability in the initial user
// namespace, or a /proc/<pid> that the job UID does not own.
func TestCheckSeizedTreeRules(t *testing.T) {
	orig := procRoot
	defer func() { procRoot = orig }()
	procRoot = t.TempDir()
	uid, gid := testJobIDs()
	u := strconv.Itoa(int(uid))
	none := "0000000000000000"

	fakeTask(t, procRoot, 10, u, none, 11, 12)
	fakeTask(t, procRoot, 11, u, none)
	fakeTask(t, procRoot, 12, u, none)
	if err := checkSeizedTree(10, uid, gid); err != nil {
		t.Fatalf("tree of the job user: %v", err)
	}
	if err := checkSeizedTree(10, 0, 0); err != nil {
		t.Fatalf("a root job has no rule: %v", err)
	}

	fakeTask(t, procRoot, 12, u+" 0", none) // a setuid task: Uid: <job> 0 ...
	if err := checkSeizedTree(10, uid, gid); err == nil || !strings.Contains(err.Error(), "pid 12 has Uid:") {
		t.Fatalf("setuid child: %v", err)
	}
	fakeTask(t, procRoot, 12, u, "0000000000002000") // CAP_NET_RAW in the initial user namespace
	if err := checkSeizedTree(10, uid, gid); err == nil || !strings.Contains(err.Error(), "pid 12 holds capabilities") {
		t.Fatalf("child with a capability: %v", err)
	}
	fakeTask(t, procRoot, 12, u, none)
	if err := os.Chmod(filepath.Join(procRoot, "12"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkSeizedTree(10, uid+1, gid); err == nil {
		t.Fatal("a tree of another UID must be refused")
	}
	if err := checkSeizedTree(99, uid, gid); err == nil {
		t.Fatal("a task that is gone must be refused")
	}
}

// T27: the adapter refuses in query-ext-files, and its PostDumpFunc fails a dump in which
// query-ext-files did not come.
func TestCheckCredentialsAfterSeizeCallbacks(t *testing.T) {
	orig := procRoot
	defer func() { procRoot = orig }()
	procRoot = t.TempDir()
	uid, gid := testJobIDs()
	fakeTask(t, procRoot, 20, strconv.Itoa(int(uid)), "0000000000000000", 21)
	fakeTask(t, procRoot, 21, strconv.Itoa(int(uid)), "0000000000000000")

	run := func() *criu_client.NotifyCallbackMulti {
		cb := &criu_client.NotifyCallbackMulti{}
		opts := types.Opts{CRIUCallback: cb}
		req := &daemon.DumpReq{Details: &daemon.Details{Slurm: &slurmpb.Slurm{PID: 20}}}
		resp := &daemon.DumpResp{State: &daemon.ProcessState{UIDs: []uint32{uid}, GIDs: []uint32{gid}}}
		_, err := CheckCredentialsAfterSeize(func(context.Context, types.Opts, *daemon.DumpResp, *daemon.DumpReq) (func() <-chan int, error) {
			return nil, nil
		})(context.Background(), opts, resp, req)
		if err != nil {
			t.Fatal(err)
		}
		return cb
	}

	cb := run()
	if err := cb.PostDump(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "sent no query-ext-files") {
		t.Fatalf("PostDump without query-ext-files: %v", err)
	}
	cb = run()
	if _, err := cb.QueryExtFiles(context.Background()); err != nil {
		t.Fatalf("query-ext-files for the job's own tree: %v", err)
	}
	if err := cb.PostDump(context.Background(), nil); err != nil {
		t.Fatalf("PostDump after the check: %v", err)
	}
	fakeTask(t, procRoot, 21, "0", "0000000000000000")
	cb = run()
	if _, err := cb.QueryExtFiles(context.Background()); err == nil || !strings.Contains(err.Error(), "refusing the dump after task seizure") {
		t.Fatalf("query-ext-files with a root task: %v", err)
	}
}

// startTree starts "sh -c '<child> & wait'" as the job user and returns the PID of sh and of
// the child, after the child has started.
func startTree(t *testing.T, setprivArgs []string, child string) (int, int) {
	t.Helper()
	args := append([]string{"--reuid=1001", "--regid=1001", "--clear-groups"}, setprivArgs...)
	args = append(args, "sh", "-c", child+" & wait")
	cmd := exec.Command("setpriv", args...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if kids, _ := childrenOf(uint32(cmd.Process.Pid)); len(kids) > 0 {
			for _, k := range kids {
				p, _ := os.FindProcess(int(k))
				_ = p.Kill()
			}
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		kids, _ := childrenOf(uint32(cmd.Process.Pid))
		if len(kids) == 1 {
			comm, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", kids[0]))
			if strings.TrimSpace(string(comm)) != "sh" && strings.TrimSpace(string(comm)) != "setpriv" {
				time.Sleep(100 * time.Millisecond)
				return cmd.Process.Pid, int(kids[0])
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the tree did not start")
	return 0, 0
}

// T27 with real tasks, as root in the test node: a user namespace that the job UID owns may
// hold capabilities, a setuid task and a task with a capability in the initial user
// namespace may not.
func TestCheckSeizedTreeRealTasks(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root: run in the test node")
	}
	if _, err := exec.LookPath("setpriv"); err != nil {
		t.Skip("setpriv not available")
	}
	dir, err := os.MkdirTemp("/var/tmp", "suid-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	suid := filepath.Join(dir, "suid-sleep")
	b, err := os.ReadFile("/usr/bin/sleep")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []error{os.Chmod(dir, 0o755), os.WriteFile(suid, b, 0o755), os.Chmod(suid, os.ModeSetuid|0o755)} {
		if e != nil {
			t.Fatal(e)
		}
	}
	for _, tc := range []struct {
		name    string
		setpriv []string
		child   string
		ok      bool
		subtree bool // check the subtree of the child: the root shell holds the capability that made it
	}{
		{"plain", nil, "sleep 60", true, false},
		{"setuid child", nil, suid + " 60", false, false},
		{"ambient capability", []string{"--inh-caps=+net_raw", "--ambient-caps=+net_raw"}, "sleep 60", false, false},
		{"owned user namespace", []string{"--inh-caps=+sys_admin", "--ambient-caps=+sys_admin"}, "unshare -U --map-root-user sleep 60", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "owned user namespace" {
				if err := exec.Command("setpriv", "--reuid=1001", "--regid=1001", "--clear-groups",
					"--inh-caps=+sys_admin", "--ambient-caps=+sys_admin",
					"unshare", "-U", "--map-root-user", "true").Run(); err != nil {
					t.Skipf("container lacks CAP_SYS_ADMIN / unshare -U permission: %v", err)
				}
			}
			root, child := startTree(t, tc.setpriv, tc.child)
			if tc.subtree {
				root = child
			}
			err := checkSeizedTree(uint32(root), 1001, 1001)
			st, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", child))
			t.Logf("%s: %v (child %d: %s)", tc.name, err, child, strings.Join(strings.Fields(strings.SplitN(string(st), "\n", 10)[8]), " "))
			if tc.ok && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

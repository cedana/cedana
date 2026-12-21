package apptainer

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func setFakeNsLinks(t *testing.T, pdir string, links map[string]string) {
	t.Helper()
	for ns, val := range links {
		p := filepath.Join(pdir, "ns", ns)
		_ = os.Remove(p)
		if err := os.Symlink(val, p); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInspectNamespacesAllModesAndCNIRefusal(t *testing.T) {
	origProc, origSysV := procRoot, sysvIPCObjectsFn
	defer func() { procRoot, sysvIPCObjectsFn = origProc, origSysV }()
	procRoot = t.TempDir()
	sysvIPCObjectsFn = func(uint32) (int, error) { return 0, nil }

	uid := uint32(os.Getuid())
	shellDir := setupFakeProc(t, procRoot, 400, 1, "bash", uid)
	payloadDir := setupFakeProc(t, procRoot, 401, 400, "python3", uid)

	baseNs := map[string]string{
		"pid":  "pid:[1000]",
		"ipc":  "ipc:[1001]",
		"uts":  "uts:[1002]",
		"net":  "net:[1003]",
		"user": "user:[1004]",
	}
	setFakeNsLinks(t, shellDir, baseNs)
	setFakeNsLinks(t, payloadDir, baseNs)

	// 1. Plain phase-1 container (no optional namespaces) -> nil namespaceSpec, MaskListFor=["mnt"].
	ns, err := inspectNamespaces(401, 400, &launchRecord{})
	if err != nil || ns != nil {
		t.Fatalf("plain container: ns=%+v err=%v", ns, err)
	}
	if got := strings.Join(ns.MaskListFor(uid, uid), ","); got != "mnt" {
		t.Fatalf("nil MaskListFor=%q want mnt", got)
	}

	// 2. Full phase-2 isolation: --pid, --ipc, --uts, --net --network=none (lo only), --fakeroot.
	setFakeNsLinks(t, payloadDir, map[string]string{
		"pid":  "pid:[2000]",
		"ipc":  "ipc:[2001]",
		"uts":  "uts:[2002]",
		"net":  "net:[2003]",
		"user": "user:[2004]",
	})
	if err := os.WriteFile(filepath.Join(payloadDir, "status"), []byte("NSpid:\t401\t30\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(payloadDir, "net"), 0o755); err != nil {
		t.Fatal(err)
	}
	loOnlyDev := "Inter-|   Receive | Transmit\n face |bytes packets|bytes packets\n    lo: 0 0 0 0\n"
	if err := os.WriteFile(filepath.Join(payloadDir, "net", "dev"), []byte(loOnlyDev), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payloadDir, "uid_map"), []byte("         0       1001          1\n         1     100000      65536\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ns, err = inspectNamespaces(401, 400, &launchRecord{ContainerArgs: []string{"--uts", "--hostname", "sim-node-1"}})
	if err != nil {
		t.Fatalf("full isolation: %v", err)
	}
	if ns == nil || !ns.PID || ns.ContainerRootPID != 30 || !ns.IPC || !ns.UTS || ns.Hostname != "sim-node-1" || !ns.NetLoopback || !ns.Fakeroot {
		t.Fatalf("unexpected namespaceSpec: %+v", ns)
	}
	if got := strings.Join(ns.MaskListFor(1001, 1001), ","); got != "user,net,ipc,uts,pid,mnt" { // an engine with the UID of the job
		t.Fatalf("MaskListFor=%q want user,net,ipc,uts,pid,mnt", got)
	}

	// T17: without --hostname the engine records its own host name. The root of the payload
	// has a file with another value, which the job can make, and the engine does not read it.
	fakeName := filepath.Join(payloadDir, "root", "proc", "sys", "kernel", "hostname")
	if err := os.MkdirAll(filepath.Dir(fakeName), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeName, []byte("name-from-the-job\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	engineName, err := os.Hostname()
	if err != nil || engineName == "" || engineName == "name-from-the-job" {
		t.Fatalf("os.Hostname() = %q, %v", engineName, err)
	}
	ns, err = inspectNamespaces(401, 400, &launchRecord{ContainerArgs: []string{"--uts"}})
	if err != nil {
		t.Fatalf("--uts without --hostname: %v", err)
	}
	if ns == nil || !ns.UTS || ns.Hostname != engineName {
		t.Fatalf("Hostname = %q, want the host name of the engine %q (namespaceSpec %+v)", ns.Hostname, engineName, ns)
	}
	// APPTAINER_HOSTNAME is the env form of --hostname; the flag wins over it.
	ns, err = inspectNamespaces(401, 400, &launchRecord{Env: []string{"APPTAINER_HOSTNAME=from-env"}})
	if err != nil || ns == nil || ns.Hostname != "from-env" {
		t.Fatalf("APPTAINER_HOSTNAME: ns=%+v err=%v", ns, err)
	}
	ns, err = inspectNamespaces(401, 400, &launchRecord{Env: []string{"SINGULARITY_HOSTNAME=legacy", "APPTAINER_HOSTNAME=current"}})
	if err != nil || ns == nil || ns.Hostname != "current" {
		t.Fatalf("APPTAINER_HOSTNAME over SINGULARITY_HOSTNAME: ns=%+v err=%v", ns, err)
	}
	ns, err = inspectNamespaces(401, 400, &launchRecord{ContainerArgs: []string{"--hostname=from-flag"}, Env: []string{"SINGULARITY_HOSTNAME=from-env"}})
	if err != nil || ns == nil || ns.Hostname != "from-flag" {
		t.Fatalf("--hostname over SINGULARITY_HOSTNAME: ns=%+v err=%v", ns, err)
	}

	// 3. CNI bridged --net with eth0 refused with FailedPrecondition.
	cniDev := "Inter-|   Receive | Transmit\n face |bytes packets|bytes packets\n    lo: 0 0 0 0\n  eth0: 100 1 100 1\n"
	if err := os.WriteFile(filepath.Join(payloadDir, "net", "dev"), []byte(cniDev), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = inspectNamespaces(401, 400, &launchRecord{})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "eth0") {
		t.Fatalf("expected CNI eth0 refusal, got %v", err)
	}
}

// T13: MaskListFor gives "user" only for a root-mapped --fakeroot container and a caller
// that has the UID of the job. A root caller and a 1-to-1 user namespace stay outside.
func TestMaskListForUserNamespace(t *testing.T) {
	const job = 1001
	fakeroot := &namespaceSpec{Fakeroot: true, PID: true}
	oneToOne := &namespaceSpec{UserNS: true, PID: true}
	for _, tc := range []struct {
		name        string
		ns          *namespaceSpec
		caller, uid uint32
		want        string
	}{
		{"fakeroot, job user", fakeroot, job, job, "user,pid,mnt"},
		{"fakeroot, root engine", fakeroot, 0, job, "pid,mnt"},
		{"fakeroot, another user", fakeroot, 1002, job, "pid,mnt"},
		{"fakeroot, root job", fakeroot, 0, 0, "pid,mnt"},
		{"1-to-1, job user", oneToOne, job, job, "pid,mnt"},
		{"1-to-1, root engine", oneToOne, 0, job, "pid,mnt"},
		{"no spec", nil, job, job, "mnt"},
	} {
		if got := strings.Join(tc.ns.MaskListFor(tc.caller, tc.uid), ","); got != tc.want {
			t.Errorf("%s: MaskListFor=%q want %q", tc.name, got, tc.want)
		}
	}
}

// T16: refuseUserNamespaceOutside refuses a 1-to-1 user namespace for each caller and
// --fakeroot for a root caller, and accepts --fakeroot for a caller with the UID of the job
// and a container with no user namespace of its own.
func TestRefuseUserNamespaceOutside(t *testing.T) {
	const job = 1001
	for _, tc := range []struct {
		name        string
		ns          *namespaceSpec
		caller, uid uint32
		refuse      bool
		hint        string
	}{
		{"1-to-1, job user", &namespaceSpec{UserNS: true}, job, job, true, "without --userns"},
		{"1-to-1, root engine", &namespaceSpec{UserNS: true, PID: true}, 0, job, true, "without --userns"},
		{"fakeroot, root engine", &namespaceSpec{Fakeroot: true}, 0, job, true, "slurm.unprivileged=true"},
		{"fakeroot, job user", &namespaceSpec{Fakeroot: true, PID: true}, job, job, false, ""},
		{"no user namespace, root engine", &namespaceSpec{PID: true, IPC: true}, 0, job, false, ""},
		{"no spec", nil, 0, job, false, ""},
	} {
		err := refuseUserNamespaceOutside(tc.ns, tc.caller, tc.uid)
		if tc.refuse != (err != nil) {
			t.Errorf("%s: err=%v, want refused=%v", tc.name, err, tc.refuse)
			continue
		}
		if err != nil && (status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), tc.hint)) {
			t.Errorf("%s: %v, want FailedPrecondition with %q", tc.name, err, tc.hint)
		}
	}
}

// An --ipc container whose IPC namespace holds SysV objects is refused: criu swrk runs in that
// namespace and does not save them. One with none is dumped, and so is one whose objects the
// engine cannot count (it warns).
func TestInspectNamespacesRefusesSysVIPCObjects(t *testing.T) {
	origProc, origFn := procRoot, sysvIPCObjectsFn
	defer func() { procRoot, sysvIPCObjectsFn = origProc, origFn }()
	procRoot = t.TempDir()
	uid := uint32(os.Getuid())
	shellDir := setupFakeProc(t, procRoot, 400, 1, "bash", uid)
	payloadDir := setupFakeProc(t, procRoot, 401, 400, "python3", uid)
	setFakeNsLinks(t, shellDir, map[string]string{"ipc": "ipc:[1001]"})
	setFakeNsLinks(t, payloadDir, map[string]string{"ipc": "ipc:[2001]"})

	var asked uint32
	for _, c := range []struct {
		n       int
		err     error
		refused bool
	}{{0, nil, false}, {3, nil, true}, {0, errors.New("EPERM"), false}} {
		sysvIPCObjectsFn = func(pid uint32) (int, error) { asked = pid; return c.n, c.err }
		ns, err := inspectNamespaces(401, 400, &launchRecord{})
		if asked != 401 {
			t.Fatalf("counted the SysV objects of pid %d, want the payload 401", asked)
		}
		if c.refused {
			if status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("n=%d: err=%v, want FailedPrecondition", c.n, err)
			}
			continue
		}
		if err != nil || ns == nil || !ns.IPC {
			t.Fatalf("n=%d err=%v: ns=%+v err=%v, want IPC dumped", c.n, c.err, ns, err)
		}
	}
}

func TestCountSysVIPCEntries(t *testing.T) {
	header := "       key      semid perms      nsems   uid   gid  cuid  cgid      otime      ctime\n"
	if got := countSysVIPCEntries([]byte(header)); got != 0 {
		t.Fatalf("header only: %d", got)
	}
	two := header +
		"         0          0   600          1  1000  1000  1000  1000          0 1700000000\n" +
		"  12345678          1   600          4  1000  1000  1000  1000          0 1700000000\n"
	if got := countSysVIPCEntries([]byte(two)); got != 2 {
		t.Fatalf("two sets: %d", got)
	}
}

// The real count joins the IPC namespace, which needs CAP_SYS_ADMIN.
func TestSysVIPCObjectsOwnNamespace(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root: setns(CLONE_NEWIPC)")
	}
	origProc := procRoot
	defer func() { procRoot = origProc }()
	procRoot = "/proc"
	want := 0
	for _, kind := range []string{"sem", "msg", "shm"} {
		b, err := os.ReadFile("/proc/sysvipc/" + kind)
		if err != nil {
			t.Fatal(err)
		}
		want += countSysVIPCEntries(b)
	}
	got, err := sysvIPCObjects(uint32(os.Getpid()))
	if errors.Is(err, syscall.EPERM) {
		t.Skipf("needs CAP_SYS_ADMIN for setns(CLONE_NEWIPC): %v", err)
	}
	if err != nil || got != want {
		t.Fatalf("sysvIPCObjects(self)=%d err=%v, want %d", got, err, want)
	}
}

// On a second dump the payload runs in a restore holder and there is no batch shell. The
// reference namespaces are those of the restore engine, the parent of the holder's starter,
// and not those of the dump engine.
func TestNamespaceRefPID(t *testing.T) {
	origProc := procRoot
	defer func() { procRoot = origProc }()
	procRoot = t.TempDir()
	uid := uint32(os.Getuid())
	setupFakeProc(t, procRoot, 250, 1, "cedana", uid)
	setupFakeProc(t, procRoot, 300, 250, "starter-suid", uid)
	setupFakeProc(t, procRoot, 310, 1, "starter-suid", uid)

	if got := namespaceRefPID(300, 77); got != 77 {
		t.Fatalf("with a shell: got %d, want 77", got)
	}
	if got := namespaceRefPID(300, 0); got != 250 {
		t.Fatalf("restored: got %d, want the restore engine 250", got)
	}
	self := uint32(os.Getpid())
	if got := namespaceRefPID(310, 0); got != self {
		t.Fatalf("starter reparented to init: got %d, want the dump engine %d", got, self)
	}
	if got := namespaceRefPID(999, 0); got != self {
		t.Fatalf("starter gone: got %d, want the dump engine %d", got, self)
	}
}

// T9: Wave 1 refuses --pid / --containall combined with --no-mount proc (or env form)
// with FailedPrecondition because nsenter never calls mount("proc", ...) in Wave 1.
func TestInspectNamespacesRefusesPidWithNoMountProc(t *testing.T) {
	origProc := procRoot
	defer func() { procRoot = origProc }()
	procRoot = t.TempDir()

	uid := uint32(os.Getuid())
	shellDir := setupFakeProc(t, procRoot, 400, 1, "bash", uid)
	payloadDir := setupFakeProc(t, procRoot, 401, 400, "python3", uid)
	setFakeNsLinks(t, shellDir, map[string]string{"pid": "pid:[1000]"})
	setFakeNsLinks(t, payloadDir, map[string]string{"pid": "pid:[2000]"})
	if err := os.WriteFile(filepath.Join(payloadDir, "status"), []byte("NSpid:\t401\t2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	refusedCases := []struct {
		name string
		rec  *launchRecord
	}{
		{"flag separate", &launchRecord{ContainerArgs: []string{"--pid", "--no-mount", "proc"}}},
		{"flag csv", &launchRecord{ContainerArgs: []string{"--containall", "--no-mount", "tmp,proc,sys"}}},
		{"flag equals", &launchRecord{ContainerArgs: []string{"-C", "--no-mount=sys,proc"}}},
		{"APPTAINER_NO_MOUNT", &launchRecord{ContainerArgs: []string{"--pid"}, Env: []string{"APPTAINER_NO_MOUNT=proc"}}},
		{"SINGULARITY_NO_MOUNT", &launchRecord{ContainerArgs: []string{"--pid"}, Env: []string{"SINGULARITY_NO_MOUNT=tmp,proc"}}},
	}
	for _, tc := range refusedCases {
		_, err := inspectNamespaces(401, 400, tc.rec)
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "--no-mount proc") {
			t.Errorf("%s: err=%v, want FailedPrecondition mentioning --no-mount proc", tc.name, err)
		}
	}

	// --no-mount tmp with --pid is still accepted.
	ns, err := inspectNamespaces(401, 400, &launchRecord{ContainerArgs: []string{"--pid", "--no-mount", "tmp"}})
	if err != nil || ns == nil || !ns.PID {
		t.Fatalf("--pid --no-mount tmp: ns=%+v err=%v", ns, err)
	}
}

package apptainer

import (
	"os"
	"path/filepath"
	"strings"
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
	origProc := procRoot
	defer func() { procRoot = origProc }()
	procRoot = t.TempDir()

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

	// 1. Plain phase-1 container (no optional namespaces) -> nil NamespaceSpec, MaskCSV="mnt".
	ns, err := InspectNamespaces(401, 400, &LaunchRecord{})
	if err != nil || ns != nil {
		t.Fatalf("plain container: ns=%+v err=%v", ns, err)
	}
	if ns.MaskCSV() != "mnt" {
		t.Fatalf("nil MaskCSV=%q want mnt", ns.MaskCSV())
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

	ns, err = InspectNamespaces(401, 400, &LaunchRecord{ContainerArgs: []string{"--uts", "--hostname", "sim-node-1"}})
	if err != nil {
		t.Fatalf("full isolation: %v", err)
	}
	if ns == nil || !ns.PID || ns.ContainerRootPID != 30 || !ns.IPC || !ns.UTS || ns.Hostname != "sim-node-1" || !ns.NetLoopback || !ns.Fakeroot {
		t.Fatalf("unexpected NamespaceSpec: %+v", ns)
	}
	if got := ns.MaskCSV(); got != "user,net,ipc,uts,pid,mnt" {
		t.Fatalf("MaskCSV=%q want user,net,ipc,uts,pid,mnt", got)
	}

	// 3. CNI bridged --net with eth0 refused with FailedPrecondition.
	cniDev := "Inter-|   Receive | Transmit\n face |bytes packets|bytes packets\n    lo: 0 0 0 0\n  eth0: 100 1 100 1\n"
	if err := os.WriteFile(filepath.Join(payloadDir, "net", "dev"), []byte(cniDev), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = InspectNamespaces(401, 400, &LaunchRecord{})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "eth0") {
		t.Fatalf("expected CNI eth0 refusal, got %v", err)
	}
}

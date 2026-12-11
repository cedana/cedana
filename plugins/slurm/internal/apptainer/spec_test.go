package apptainer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func setupFakeProc(t *testing.T, root string, pid, ppid uint32, comm string, uid uint32) string {
	t.Helper()
	pdir := filepath.Join(root, strconv.FormatUint(uint64(pid), 10))
	if err := os.MkdirAll(filepath.Join(pdir, "ns"), 0o755); err != nil {
		t.Fatal(err)
	}
	stat := fmt.Sprintf("%d (%s) S %d 100 100 0 -1 0\n", pid, comm, ppid)
	if err := os.WriteFile(filepath.Join(pdir, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pdir, "comm"), []byte(comm+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := fmt.Sprintf("Uid:\t%d\t%d\t%d\t%d\nGid:\t%d\t%d\t%d\t%d\n", uid, uid, uid, uid, uid, uid, uid, uid)
	if err := os.WriteFile(filepath.Join(pdir, "status"), []byte(st), 0o644); err != nil {
		t.Fatal(err)
	}
	return pdir
}

func TestLookupLaunchForPayloadAndSpecRoundTrip(t *testing.T) {
	origProc, origRec := procRoot, recordDir
	defer func() {
		procRoot, recordDir = origProc, origRec
	}()
	procRoot = t.TempDir()
	recordDir = t.TempDir()

	uid := uint32(os.Getuid())
	setupFakeProc(t, procRoot, 100, 1, "bash", uid)
	setupFakeProc(t, procRoot, 101, 100, "starter-suid", uid)
	setupFakeProc(t, procRoot, 102, 101, "appinit", uid)
	setupFakeProc(t, procRoot, 103, 102, ".cedana-pid-shim", uid)
	setupFakeProc(t, procRoot, 104, 103, "python3", uid)

	// Without record -> starter-suid detected with actionable FailedPrecondition.
	_, _, _, err := lookupLaunchForPayload(104, 555)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "no Cedana launch record") {
		t.Fatalf("expected missing-record FailedPrecondition, got %v", err)
	}

	// Write launch record for job 555 starter 101.
	sif := filepath.Join(t.TempDir(), "my.sif")
	if err := os.WriteFile(sif, []byte("sif"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := launchRecord{
		Version:       1,
		JobID:         "555",
		StarterPID:    101,
		Binary:        "/usr/bin/apptainer",
		Subcommand:    "exec",
		ContainerArgs: []string{"--bind", "/scratch/u"},
		ImagePath:     sif,
		PayloadArgv:   []string{"python3", "train.py"},
		WorkDir:       "/home/u",
	}
	raw, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(recordDir, "cedana-apptainer-555-101.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	gotRec, starterPID, shellPID, err := lookupLaunchForPayload(104, 555)
	if err != nil {
		t.Fatalf("lookupLaunchForPayload: %v", err)
	}
	if starterPID != 101 || shellPID != 100 || gotRec.ImagePath != sif {
		t.Fatalf("starter=%d shell=%d rec=%+v", starterPID, shellPID, gotRec)
	}
	if err := validateLiveContainer(gotRec); err != nil {
		t.Fatalf("validateLiveContainer: %v", err)
	}

	// Non-Apptainer process returns (nil, 0, 0, nil).
	setupFakeProc(t, procRoot, 200, 100, "python3", uid)
	nonRec, sp, shp, err := lookupLaunchForPayload(200, 555)
	if err != nil || nonRec != nil || sp != 0 || shp != 0 {
		t.Fatalf("non-apptainer: rec=%v sp=%d shp=%d err=%v", nonRec, sp, shp, err)
	}

	// Save & load spec from DumpFs (and verify absent returns nil, nil).
	dumpFs := afero.NewMemMapFs()
	loaded, err := loadSpecFromDump(dumpFs)
	if err != nil || loaded != nil {
		t.Fatalf("absent spec: loaded=%v err=%v", loaded, err)
	}
	spec := specFromLaunchRecord(gotRec)
	if err := saveSpecToDump(dumpFs, spec); err != nil {
		t.Fatal(err)
	}
	loaded, err = loadSpecFromDump(dumpFs)
	if err != nil || loaded == nil || loaded.ImagePath != sif {
		t.Fatalf("loaded spec=%+v err=%v", loaded, err)
	}
}

// T29: a launch record for an ancestor whose comm is not starter or starter-suid has no
// effect, and shellSignalAllowed is false for a process of another UID and for a process
// that is not below cedana-slurm-task.
func TestLaunchRecordNeedsStarterAndShellSignalRules(t *testing.T) {
	origProc, origRec := procRoot, recordDir
	defer func() { procRoot, recordDir = origProc, origRec }()
	procRoot = t.TempDir()
	recordDir = t.TempDir()
	uid := uint32(os.Getuid())

	// A record that names the PID of the job's own bash, which is not an Apptainer runtime.
	setupFakeProc(t, procRoot, 300, 1, "slurmstepd", 0)
	setupFakeProc(t, procRoot, 301, 300, "cedana-slurm-ta", uid)
	setupFakeProc(t, procRoot, 302, 301, "bash", uid)
	setupFakeProc(t, procRoot, 303, 302, "python3", uid)
	raw, _ := json.Marshal(launchRecord{Version: 1, JobID: "900", StarterPID: 302, Subcommand: "exec", ImagePath: "/x.sif"})
	if err := os.WriteFile(filepath.Join(recordDir, "cedana-apptainer-900-302.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	rec, starter, _, err := lookupLaunchForPayload(303, 900)
	if err != nil || rec != nil || starter != 0 {
		t.Fatalf("record for bash: rec=%+v starter=%d err=%v", rec, starter, err)
	}

	if !shellSignalAllowed(302, uid) {
		t.Fatal("the job's shell below cedana-slurm-task must be signalled")
	}
	if shellSignalAllowed(300, uid) || shellSignalAllowed(300, 0) {
		t.Fatal("slurmstepd must not be signalled")
	}
	if shellSignalAllowed(302, uid+1) {
		t.Fatal("a process of another UID must not be signalled")
	}
	setupFakeProc(t, procRoot, 400, 1, "bash", uid) // not below the task wrapper
	if shellSignalAllowed(400, uid) || shellSignalAllowed(0, uid) || shellSignalAllowed(1, uid) {
		t.Fatal("a process outside the job must not be signalled")
	}
}

// T36: loadLaunchRecordFile refuses a symbolic link and returns at once for a FIFO at the
// record path, and lookupHolderRecordByMntNs ignores a record whose starter PID is not an
// Apptainer starter.
func TestLaunchRecordReadRules(t *testing.T) {
	origProc, origRec := procRoot, recordDir
	defer func() { procRoot, recordDir = origProc, origRec }()
	procRoot = t.TempDir()
	recordDir = t.TempDir()
	uid := uint32(os.Getuid())

	secret := filepath.Join(t.TempDir(), "secret.json")
	raw, _ := json.Marshal(launchRecord{Version: 1, JobID: "900", StarterPID: 500, Subcommand: "exec", ImagePath: "/x.sif"})
	if err := os.WriteFile(secret, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(recordDir, "cedana-apptainer-900-500.json")); err != nil {
		t.Fatal(err)
	}
	rec, found, err := loadLaunchRecordFile(900, 500, uid)
	if rec != nil || !found || status.Code(err) != codes.PermissionDenied {
		t.Fatalf("symbolic link: rec=%+v found=%v err=%v", rec, found, err)
	}

	fifo := filepath.Join(recordDir, "cedana-apptainer-900-501.json")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := loadLaunchRecordFile(900, 501, uid)
		done <- err
	}()
	select {
	case err := <-done:
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("FIFO: err=%v", err)
		}
	case <-time.After(2 * time.Second):
		// Open the other end so that the blocked reader ends.
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
		t.Fatal("loadLaunchRecordFile blocked on a FIFO")
	}

	// A holder record: the payload shares the mount namespace of a child of the starter PID.
	nsLink := func(pid uint32, link string) {
		t.Helper()
		p := filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10), "ns", "mnt")
		_ = os.Remove(p)
		if err := os.Symlink(link, p); err != nil {
			t.Fatal(err)
		}
	}
	setupFakeProc(t, procRoot, 600, 1, "bash", uid)
	setupFakeProc(t, procRoot, 601, 600, "holder-pause", uid)
	setupFakeProc(t, procRoot, 610, 1, "python3", uid)
	nsLink(601, "mnt:[4026532999]")
	nsLink(610, "mnt:[4026532999]")
	raw, _ = json.Marshal(launchRecord{Version: 1, JobID: "900", StarterPID: 600, Subcommand: "exec", ImagePath: "/x.sif"})
	if err := os.WriteFile(filepath.Join(recordDir, "cedana-apptainer-900-600.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if rec, starter, err := lookupHolderRecordByMntNs(610, 900, uid); rec != nil || starter != 0 || err != nil {
		t.Fatalf("record for a PID that is not a starter: rec=%+v starter=%d err=%v", rec, starter, err)
	}
	setupFakeProc(t, procRoot, 600, 1, "starter", uid)
	if rec, starter, err := lookupHolderRecordByMntNs(610, 900, uid); rec == nil || starter != 600 || err != nil {
		t.Fatalf("record for a starter: rec=%+v starter=%d err=%v", rec, starter, err)
	}
}

// A root job (ownerUID 0) accepts only a record that root owns. A record that another
// user planted in the world-writable record directory is refused, both by the direct
// lookup and by the holder-record glob.
func TestLaunchRecordRootJobRefusesForeignOwner(t *testing.T) {
	origProc, origRec := procRoot, recordDir
	defer func() { procRoot, recordDir = origProc, origRec }()
	procRoot = t.TempDir()
	recordDir = t.TempDir()

	const foreignUID = 65534
	plant := func(name string, rec launchRecord) {
		t.Helper()
		raw, _ := json.Marshal(rec)
		p := filepath.Join(recordDir, name)
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if os.Getuid() == 0 {
			if err := os.Chown(p, foreignUID, foreignUID); err != nil {
				t.Fatal(err)
			}
		}
	}
	forged := launchRecord{Version: 1, JobID: "900", StarterPID: 700, Subcommand: "exec",
		ImagePath: "/x.sif", Binary: "/tmp/evil", Env: []string{"LD_PRELOAD=/tmp/evil.so"}}

	plant("cedana-apptainer-900-700.json", forged)
	if rec, found, err := loadLaunchRecordFile(900, 700, 0); rec != nil || !found || status.Code(err) != codes.PermissionDenied {
		t.Fatalf("direct lookup of a foreign record for a root job: rec=%+v found=%v err=%v", rec, found, err)
	}

	setupFakeProc(t, procRoot, 700, 1, "starter", 0)
	setupFakeProc(t, procRoot, 701, 700, "holder-pause", 0)
	setupFakeProc(t, procRoot, 710, 1, "python3", 0)
	for _, pid := range []uint32{701, 710} {
		p := filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10), "ns", "mnt")
		if err := os.Symlink("mnt:[4026532999]", p); err != nil {
			t.Fatal(err)
		}
	}
	plant("cedana-apptainer-900-0.json", forged)
	if rec, starter, err := lookupHolderRecordByMntNs(710, 900, 0); rec != nil || starter != 0 || err != nil {
		t.Fatalf("holder glob took a foreign record for a root job: rec=%+v starter=%d err=%v", rec, starter, err)
	}
}

package apptainer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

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
	_, _, _, err := LookupLaunchForPayload(104, 555)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "no Cedana launch record") {
		t.Fatalf("expected missing-record FailedPrecondition, got %v", err)
	}

	// Write launch record for job 555 starter 101.
	sif := filepath.Join(t.TempDir(), "my.sif")
	if err := os.WriteFile(sif, []byte("sif"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := LaunchRecord{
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

	gotRec, starterPID, shellPID, err := LookupLaunchForPayload(104, 555)
	if err != nil {
		t.Fatalf("LookupLaunchForPayload: %v", err)
	}
	if starterPID != 101 || shellPID != 100 || gotRec.ImagePath != sif {
		t.Fatalf("starter=%d shell=%d rec=%+v", starterPID, shellPID, gotRec)
	}
	if err := ValidateLiveContainer(gotRec); err != nil {
		t.Fatalf("ValidateLiveContainer: %v", err)
	}

	// Non-Apptainer process returns (nil, 0, 0, nil).
	setupFakeProc(t, procRoot, 200, 100, "python3", uid)
	nonRec, sp, shp, err := LookupLaunchForPayload(200, 555)
	if err != nil || nonRec != nil || sp != 0 || shp != 0 {
		t.Fatalf("non-apptainer: rec=%v sp=%d shp=%d err=%v", nonRec, sp, shp, err)
	}

	// Save & load spec from DumpFs (and verify absent returns nil, nil).
	dumpFs := afero.NewMemMapFs()
	loaded, err := LoadSpecFromDump(dumpFs)
	if err != nil || loaded != nil {
		t.Fatalf("absent spec: loaded=%v err=%v", loaded, err)
	}
	spec := SpecFromLaunchRecord(gotRec)
	if err := SaveSpecToDump(dumpFs, spec); err != nil {
		t.Fatal(err)
	}
	loaded, err = LoadSpecFromDump(dumpFs)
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
	raw, _ := json.Marshal(LaunchRecord{Version: 1, JobID: "900", StarterPID: 302, Subcommand: "exec", ImagePath: "/x.sif"})
	if err := os.WriteFile(filepath.Join(recordDir, "cedana-apptainer-900-302.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	rec, starter, _, err := LookupLaunchForPayload(303, 900)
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

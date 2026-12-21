package apptainer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func capLines(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && strings.HasPrefix(f[0], "Cap") {
			out[strings.TrimSuffix(f[0], ":")] = f[1]
		}
	}
	return out
}

// T28: the holder that launchHolder starts has CapInh, CapPrm, CapEff, and CapAmb equal to 0,
// and the engine has its ambient set after the launch. The test is meaningful when the test
// process has inheritable and ambient capabilities, as the restore engine has in
// UNPRIVILEGED=1 mode: run it under setpriv --inh-caps/--ambient-caps as a non-root user.
func TestLaunchHolderWithoutCapabilities(t *testing.T) {
	if os.Getuid() == 0 {
		// A root process gets the full permitted set on exec. The restore engine has the UID
		// of the job in each mode, so only a non-root engine is meaningful here.
		t.Skip("run as a non-root user with inheritable and ambient capabilities")
	}
	origHelper, origRec := apptainerHelperDir, recordDir
	defer func() { apptainerHelperDir, recordDir = origHelper, origRec }()
	tmp := t.TempDir()
	recordDir = tmp
	apptainerHelperDir = filepath.Join(tmp, "apptainer-helper")
	if err := os.MkdirAll(apptainerHelperDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apptainerHelperDir, "holder-pause"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The apptainer of the test writes its capability lines, then signals readiness.
	fake := filepath.Join(tmp, "apptainer")
	script := `#!/bin/sh
prev=""
for a in "$@"; do
  if [ "$prev" = "-B" ]; then case "$a" in *:/.cedana-ready) READY_DIR="${a%%:*}" ;; esac; fi
  prev="$a"
done
grep '^Cap' /proc/self/status > "$READY_DIR/caps"
echo $$ > "$READY_DIR/pid"
trap 'exit 0' TERM INT
while true; do sleep 0.05; done
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	sif := filepath.Join(tmp, "app.sif")
	if err := os.WriteFile(sif, []byte("sif"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := threadCaps(t)
	if strings.Trim(before["CapAmb"], "0") == "" {
		// Without an ambient capability the holder has none in each case, and the test
		// would pass for a launchHolder that drops nothing.
		t.Skip("the test process has no ambient capability: run it under setpriv --inh-caps=+sys_ptrace --ambient-caps=+sys_ptrace")
	}

	h, err := launchHolderWithGPU(context.Background(), &containerSpec{
		Version: 1, Binary: fake, Subcommand: "exec", ImagePath: sif, WorkDir: tmp,
	}, "", 801, restoreGPUConfig{})
	if err != nil {
		t.Fatalf("launchHolder: %v", err)
	}
	defer h.Stop()

	var holder map[string]string
	deadline := time.Now().Add(5 * time.Second)
	for holder == nil && time.Now().Before(deadline) {
		status := filepath.Join("/proc", strconv.FormatUint(uint64(h.PID), 10), "status")
		if b, err := os.ReadFile(status); err == nil && len(b) > 0 {
			holder = capLines(t, status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, k := range []string{"CapInh", "CapPrm", "CapEff", "CapAmb"} {
		if strings.Trim(holder[k], "0") != "" {
			t.Errorf("holder %s = %s, want 0", k, holder[k])
		}
	}
	// Capability sets are per thread. The thread that started the holder is not used again
	// (Go parks it if it is the main thread), so read those of a thread that runs goroutines.
	after := threadCaps(t)
	if after["CapAmb"] != before["CapAmb"] || after["CapInh"] != before["CapInh"] {
		t.Errorf("engine capabilities changed: before %v after %v", before, after)
	}
	t.Logf("engine CapInh=%s CapAmb=%s, holder %v", before["CapInh"], before["CapAmb"], holder)

	// The holder outlives the OS thread that started it.
	time.Sleep(500 * time.Millisecond)
	if err := syscall.Kill(int(h.PID), 0); err != nil {
		t.Fatalf("holder %d died after the starting thread ended: %v", h.PID, err)
	}
}

// threadCaps returns the capability lines of an OS thread that runs goroutines.
func threadCaps(t *testing.T) map[string]string {
	t.Helper()
	out := make(chan map[string]string, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		out <- capLines(t, "/proc/thread-self/status")
	}()
	return <-out
}

// TestLaunchHolderRealApptainer starts a real Apptainer holder when CEDANA_TEST_APPTAINER_SIF
// names a .sif image and the apptainer-helper is installed. The holder must have no capability and
// must outlive the OS thread that started it, which Apptainer's starter could otherwise
// watch with a parent-death signal.
func TestLaunchHolderRealApptainer(t *testing.T) {
	sif := os.Getenv("CEDANA_TEST_APPTAINER_SIF")
	if sif == "" {
		t.Skip("CEDANA_TEST_APPTAINER_SIF is not set")
	}
	bin, err := resolveApptainerBinary("")
	if err != nil {
		t.Skip(err)
	}
	h, err := launchHolderWithGPU(context.Background(), &containerSpec{
		Version: 1, Binary: bin, Subcommand: "exec", ImagePath: sif, WorkDir: t.TempDir(),
	}, "", 802, restoreGPUConfig{})
	if err != nil {
		t.Fatalf("launchHolder: %v", err)
	}
	defer h.Stop()
	time.Sleep(2 * time.Second)
	if err := syscall.Kill(int(h.PID), 0); err != nil {
		t.Fatalf("holder %d died after the starting thread ended: %v", h.PID, err)
	}
	holder := capLines(t, filepath.Join("/proc", strconv.FormatUint(uint64(h.PID), 10), "status"))
	for _, k := range []string{"CapInh", "CapPrm", "CapEff", "CapAmb"} {
		if strings.Trim(holder[k], "0") != "" {
			t.Errorf("holder %s = %s, want 0", k, holder[k])
		}
	}
	t.Logf("holder %d alive after 2 s with %v", h.PID, holder)
}

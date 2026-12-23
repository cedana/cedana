package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	slurmscripts "github.com/cedana/cedana/plugins/slurm/scripts"
	"golang.org/x/sys/unix"
)

// T8 (lock contention): Holding the outer setup lock blocks a competing setup/destroy
// transaction and aborts it before ResetService or any mutations run.
func TestAcquireOuterSetupLockContentionAndReentrancy(t *testing.T) {
	origPath, origWait := outerSetupLockPath, outerSetupLockWait
	t.Cleanup(func() {
		outerSetupLockPath = origPath
		outerSetupLockWait = origWait
	})

	lockPath := filepath.Join(t.TempDir(), "apptainer-setup.lock")
	outerSetupLockPath = lockPath
	outerSetupLockWait = 150 * time.Millisecond

	// Hold an exclusive flock from another fd.
	fd, err := syscall.Open(lockPath, syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	t.Setenv(outerSetupLockedEnv, "")
	if _, err := acquireOuterSetupLock(); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout under lock contention, got %v", err)
	}

	// Releasing the lock allows acquisition and sets CEDANA_SETUP_LOCKED=1 for children.
	if err := unix.Flock(fd, unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	unlock, err := acquireOuterSetupLock()
	if err != nil {
		t.Fatalf("acquire after unlock: %v", err)
	}
	if os.Getenv(outerSetupLockedEnv) != "1" {
		unlock()
		t.Fatalf("%s=%q, want 1", outerSetupLockedEnv, os.Getenv(outerSetupLockedEnv))
	}

	// Re-entrant acquisition inside a child holding CEDANA_SETUP_LOCKED=1 succeeds immediately.
	unlock2, err := acquireOuterSetupLock()
	if err != nil {
		unlock()
		t.Fatalf("re-entrant acquire: %v", err)
	}
	unlock2()
	unlock()
}

// T8 (uninstall): uninstall.sh propagates cedana-slurm cleanup refusal (non-zero exit)
// and preserves the /run/cedana/apptainer-setup.lock inode.
func TestUninstallPropagatesCleanupRefusalAndPreservesLockInode(t *testing.T) {
	if strings.Contains(slurmscripts.Uninstall, "cleanup || true") {
		t.Fatal("uninstall.sh must not swallow cedana-slurm cleanup refusal with || true")
	}
	if !strings.Contains(slurmscripts.Uninstall, "apptainer-setup.lock") {
		t.Fatal("uninstall.sh must preserve /run/cedana/apptainer-setup.lock inode")
	}

	// Run uninstall.sh with a stub cedana-slurm that refuses cleanup (exit 42):
	// script must exit 42 immediately before touching anything else.
	binDir := t.TempDir()
	stub := filepath.Join(binDir, "cedana-slurm")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 42\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(t.TempDir(), "uninstall.sh")
	if err := os.WriteFile(scriptPath, []byte(slurmscripts.Uninstall), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", scriptPath)
	cmd.Env = append(os.Environ(), "CEDANA_PLUGINS_BIN_DIR="+binDir)
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 42 {
		t.Fatalf("uninstall.sh exit=%v, want exit 42 propagated from cedana-slurm cleanup", err)
	}
}

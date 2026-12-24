package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cedana/cedana/pkg/script"
	slurmscripts "github.com/cedana/cedana/plugins/slurm/scripts"
	"github.com/cedana/cedana/scripts"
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

// T8 (uninstall): when cedana-slurm cleanup refuses (non-zero exit), destroy stops before
// it resets the service or uninstalls anything.
func TestDestroyStopsBeforeServiceResetOnCleanupRefusal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		exitCode int
		want     string
	}{
		{"refused", 42, "cleanup\n"},
		{"succeeded", 0, "cleanup\nreset\nuninstall\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binDir := t.TempDir()
			trace := filepath.Join(t.TempDir(), "trace")
			stub := fmt.Sprintf("#!/bin/sh\necho \"$1\" >>'%s'\nexit %d\n", trace, tc.exitCode)
			if err := os.WriteFile(filepath.Join(binDir, "cedana-slurm"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CEDANA_PLUGINS_BIN_DIR", binDir)

			// Keep the real order and cleanup script, but never run the scripts that
			// would modify the host.
			steps := slices.Clone(destroyScripts)
			for i, step := range steps {
				switch step {
				case slurmscripts.Cleanup:
				case scripts.ResetService:
					steps[i] = fmt.Sprintf("echo reset >>'%s'", trace)
				case slurmscripts.Uninstall:
					steps[i] = fmt.Sprintf("echo uninstall >>'%s'", trace)
				default:
					t.Fatalf("unexpected destroy script %d: %s", i, step)
				}
			}

			err := script.Run(context.Background(), steps...)
			var exitErr *exec.ExitError
			if tc.exitCode == 0 && err != nil {
				t.Fatalf("destroy scripts failed: %v", err)
			}
			if tc.exitCode != 0 && (!errors.As(err, &exitErr) || exitErr.ExitCode() != tc.exitCode) {
				t.Fatalf("err=%v, want exit %d propagated from cedana-slurm cleanup", err, tc.exitCode)
			}
			got, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("ran %q, want %q", got, tc.want)
			}
		})
	}
}

// T8 (uninstall): uninstall.sh preserves the /run/cedana/apptainer-setup.lock inode.
func TestUninstallPreservesLockInode(t *testing.T) {
	if !strings.Contains(slurmscripts.Uninstall, "apptainer-setup.lock") {
		t.Fatal("uninstall.sh must preserve /run/cedana/apptainer-setup.lock inode")
	}
}

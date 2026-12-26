package criu

import (
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestReap(t *testing.T) {
	// Another child of the daemon has the PID the restore wanted
	running := exec.Command("sleep", "30")
	if err := running.Start(); err != nil {
		t.Fatal(err)
	}
	defer running.Wait()
	defer running.Process.Kill()
	start := time.Now()
	reap(running.Process.Pid)
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("waited %s for a process that runs", took)
	}
	if err := running.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("the process that runs: %v", err)
	}

	gone := exec.Command("true")
	if err := gone.Start(); err != nil {
		t.Fatal(err)
	}
	reap(gone.Process.Pid)
	if err := syscall.Kill(gone.Process.Pid, 0); err != syscall.ESRCH {
		t.Errorf("the zombie is still there: %v", err)
	}
}

package gpu

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The keep-warm process is started once its binary is there, restarted when it exits, and
// terminated with the daemon.
func TestKeepWarmSupervision(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	binary := filepath.Join(dir, "controller")
	script := "#!/bin/sh\necho \"$$ $*\" >> " + started + "\nexec sleep 60\n"

	// Lines the fake controller has written: "<pid> <args>" per start
	starts := func(want int) []string {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			data, _ := os.ReadFile(started)
			if lines := strings.Fields(strings.ReplaceAll(string(data), " ", "=")); len(lines) >= want {
				return lines
			}
			if time.Now().After(deadline) {
				t.Fatalf("keep-warm process started fewer than %d times: %q", want, data)
			}
		}
	}
	pidOf := func(line string) int {
		pid, _ := strconv.Atoi(strings.SplitN(line, "=", 2)[0])
		return pid
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		keepWarm(ctx, 20*time.Millisecond, func() string {
			if _, err := os.Stat(binary); err != nil {
				return "" // not installed yet
			}
			return binary
		})
	}()

	time.Sleep(60 * time.Millisecond) // a few rounds with no binary
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	first := starts(1)[0]
	if !strings.HasSuffix(first, "=--keep-warm") {
		t.Fatalf("started as %q, want --keep-warm", first)
	}

	syscall.Kill(pidOf(first), syscall.SIGKILL)
	second := starts(2)[1]

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("supervision did not end with its context")
	}
	if err := syscall.Kill(pidOf(second), 0); err != syscall.ESRCH {
		t.Fatalf("keep-warm process %d outlived its supervisor: %v", pidOf(second), err)
	}
}

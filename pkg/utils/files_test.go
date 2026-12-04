package utils

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A file written right before the timeout fires, e.g. a pid file written by a runtime that
// then exits (crun --detach), is still returned rather than timing out
func TestWaitForFileWrittenBeforeTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pid")
	os.WriteFile(path, []byte("1234"), 0o644)

	timeout := make(chan struct{})
	close(timeout) // already fired, before the first tick

	data, err := WaitForFile(context.Background(), path, timeout)
	if err != nil {
		t.Fatalf("got error %v, want the file", err)
	}
	if string(data) != "1234" {
		t.Errorf("got %q, want %q", data, "1234")
	}
}

func TestWaitForFileTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing")

	timeout := make(chan struct{})
	close(timeout)

	if _, err := WaitForFile(context.Background(), path, timeout); err == nil {
		t.Error("got no error for a file that never appeared")
	}
}

func TestUseOwnTempDir(t *testing.T) {
	parent := t.TempDir()
	t.Setenv("TMPDIR", parent)

	done, err := UseOwnTempDir(0o711)
	if err != nil {
		t.Fatal(err)
	}
	dir := os.TempDir()
	if filepath.Dir(dir) != parent || !strings.HasPrefix(filepath.Base(dir), OWN_TEMP_DIR_PREFIX) {
		t.Fatalf("TMPDIR is %s, want %s/%s*", dir, parent, OWN_TEMP_DIR_PREFIX)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o711 {
		t.Errorf("mode %o, want 711", info.Mode().Perm())
	}
	f, err := os.CreateTemp("", "work-*")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if filepath.Dir(f.Name()) != dir {
		t.Errorf("temporary file %s not in %s", f.Name(), dir)
	}

	done()
	if os.TempDir() != parent {
		t.Errorf("TMPDIR is %s after, want %s back", os.TempDir(), parent)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("%s left behind: %v", dir, err)
	}

	// TMPDIR unset before: unset after. Another mode: the one asked for.
	os.Unsetenv("TMPDIR")
	done, err = UseOwnTempDir(0o750)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(os.TempDir()); err != nil || info.Mode().Perm() != 0o750 {
		t.Errorf("mode of %s: %v (%v), want 750", os.TempDir(), info, err)
	}
	done()
	if v, set := os.LookupEnv("TMPDIR"); set {
		t.Errorf("TMPDIR is %q after, want it unset", v)
	}
}

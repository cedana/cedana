package plugins

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBrokenPlugin(t *testing.T) {
	saved := LibDir
	defer func() { LibDir = saved; clear(broken) }()
	LibDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(LibDir, "libcedana-runc.so"), []byte("not a plugin"), 0o644); err != nil {
		t.Fatal(err)
	}
	if loaded := loadPlugins(); len(loaded) != 0 {
		t.Errorf("loaded: %v", loaded)
	}
	if len(broken) != 1 || broken["runc"] == nil {
		t.Errorf("broken: %v", broken)
	}
}

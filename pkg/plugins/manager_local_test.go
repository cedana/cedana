package plugins

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

// Getting a plugin syncs its install state into the copy returned, never into the global
// Registry: concurrent dumps each get a plugin, and writing into the shared Registry from
// all of them was a data race (found by the race-detector CI job)
func TestLocalManagerGetLeavesRegistryAlone(t *testing.T) {
	originalBinDir := BinDir
	t.Cleanup(func() { BinDir = originalBinDir })
	BinDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(BinDir, "criu"), []byte("#!/bin/sh\necho 'Version: 4.2'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	registryChecksum := func() string {
		for _, p := range Registry {
			if p.Name == "criu" {
				return p.Binaries[0].Checksum
			}
		}
		t.Fatal("no criu in the registry")
		return ""
	}
	before := registryChecksum()

	m := NewLocalManager()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 10 {
				if p := m.Get("criu"); p == nil || p.Binaries[0].Checksum == "" {
					t.Error("Get didn't sync the plugin it returned")
				}
				m.IsInstalled("criu")
				if _, err := m.List(false, "criu"); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()

	if after := registryChecksum(); after != before {
		t.Errorf("the global Registry was modified: criu's checksum %q -> %q", before, after)
	}
}

// Every user who runs a file with capabilities has them, so criu gets only those that it says it is made
// for: one from before it was gets none
func TestLocalManagerInstallCaps(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a file capabilities")
	}
	originalBinDir := BinDir
	t.Cleanup(func() { BinDir = originalBinDir })
	for _, tc := range []struct {
		name, script string
		caps         bool
	}{
		{"made for it", "[ \"$1\" = " + CapsFlag + " ] && echo 19 40", true},
		{"not made for it", "[ \"$1\" != " + CapsFlag + " ]", false},
		{"says something else", "echo usage", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			BinDir = t.TempDir()
			src := t.TempDir()
			if err := os.WriteFile(filepath.Join(src, "criu"), []byte("#!/bin/sh\n"+tc.script+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			m := NewLocalManager()
			m.searchPath = src
			if installed, errs := install(m, "criu"); installed != 1 || len(errs) > 0 {
				t.Fatalf("installed %d with errors %v", installed, errs)
			}
			data := make([]byte, 64)
			n, err := unix.Getxattr(filepath.Join(BinDir, "criu"), "security.capability", data)
			if err == unix.ENOTSUP {
				t.Skip("this filesystem doesn't keep capabilities")
			}
			if has := err == nil; has != tc.caps {
				t.Errorf("has capabilities: %v, want %v (%v)", has, tc.caps, err)
			}
			// As setcap cap_sys_ptrace,cap_checkpoint_restore=ep writes them
			if want := "\x01\x00\x00\x02\x00\x00\x08\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00"; tc.caps && string(data[:n]) != want {
				t.Errorf("capabilities are % x, want % x", data[:n], want)
			}
		})
	}
}

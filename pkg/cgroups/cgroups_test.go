package cgroups

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeProcs(t *testing.T, dir string, pids ...int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, pid := range pids {
		lines = append(lines, fmt.Sprint(pid))
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCgroupProcsIncludesSubCgroups(t *testing.T) {
	root := t.TempDir()
	writeProcs(t, root, 10, 11, 20)                      // the application, and the controller that joined it
	writeProcs(t, filepath.Join(root, "nested"), 12, 10) // the application's own sub-cgroup

	pids, err := Procs(root)
	if err != nil {
		t.Fatalf("Procs: %v", err)
	}
	slices.Sort(pids)
	if !slices.Equal(pids, []int{10, 11, 12, 20}) {
		t.Fatalf("got %v, want [10 11 12 20]", pids)
	}
}

func TestCgroupProcsMissingRoot(t *testing.T) {
	if _, err := Procs(filepath.Join(t.TempDir(), "gone")); err == nil {
		t.Fatalf("no error for a missing cgroup")
	}
}

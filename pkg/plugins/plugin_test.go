package plugins

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBinaryFormat(t *testing.T) {
	dir := t.TempDir()
	binary := func(name, script string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cases := []struct {
		name, script string
		want         uint32
	}{
		{"answers", `[ "$1" = --checkpoint-format ] && echo 3`, 3},
		{"does not know the flag", "echo unknown option >&2; exit 1", 0},
		{"prints something else", "echo v1.2.3", 0},
	}
	for _, c := range cases {
		if got := BinaryFormat(binary(c.name, c.script)); got != c.want {
			t.Errorf("%s: format %d, want %d", c.name, got, c.want)
		}
	}
	if got := BinaryFormat(filepath.Join(dir, "missing")); got != 0 {
		t.Errorf("missing binary: format %d, want 0", got)
	}
}

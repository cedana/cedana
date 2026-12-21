package plugins

import (
	"maps"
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
		facts        map[string]string
	}{
		{"answers", `[ "$1" = --checkpoint-format ] && echo 3`, 3, nil},
		{"answers with facts", `printf '1\ndriver.version=580.159.04\nnot a fact\ncuda.version=13.0\n'`, 1,
			map[string]string{"driver.version": "580.159.04", "cuda.version": "13.0"}},
		{"does not know the flag", "echo unknown option >&2; exit 1", 0, nil},
		{"prints something else", "echo v1.2.3", 0, nil},
	}
	for _, c := range cases {
		got, facts := BinaryFormat(binary(c.name, c.script))
		if got != c.want || !maps.Equal(facts, c.facts) {
			t.Errorf("%s: format %d with %v, want %d with %v", c.name, got, facts, c.want, c.facts)
		}
	}
	if got, _ := BinaryFormat(filepath.Join(dir, "missing")); got != 0 {
		t.Errorf("missing binary: format %d, want 0", got)
	}
}

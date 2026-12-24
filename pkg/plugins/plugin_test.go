package plugins

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestBinaryVersion(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "binary")
	for out, want := range map[string]string{"cedana-gpu 1.2.3\nof today\n": "v1.2.3", "v1.2.3-4-gabc": "v1.2.3-4-gabc", "": "unknown"} {
		if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf '"+out+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := BinaryVersion(binary); got != want {
			t.Errorf("%q: version %s, want %s", out, got, want)
		}
	}
	if got := BinaryVersion(binary + "-missing"); got != "unknown" {
		t.Errorf("missing binary: version %s", got)
	}
}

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

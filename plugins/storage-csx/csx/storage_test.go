package csx

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestBasesOf(t *testing.T) {
	for _, c := range []struct {
		content string
		want    []string
	}{
		{"86a814f1-9f58-4992-8974-91a5537e344b", []string{"86a814f1-9f58-4992-8974-91a5537e344b"}},
		{"86a814f1\n", []string{"86a814f1"}},
		{"86a814f1\n4f099bb5\n", []string{"86a814f1", "4f099bb5"}},
		{"", nil},
		{"..", nil},
		{"86a814f1\n../elsewhere", nil},
		{"/abs/path", nil},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, gpuDedupBaseFile), []byte(c.content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := basesOf(dir); !slices.Equal(got, c.want) {
			t.Errorf("basesOf(%q) = %q, want %q", c.content, got, c.want)
		}
	}
	if got := basesOf(t.TempDir()); got != nil {
		t.Errorf("basesOf without the file = %q, want none", got)
	}
}

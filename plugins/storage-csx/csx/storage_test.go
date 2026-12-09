package csx

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBaseOf(t *testing.T) {
	for _, c := range []struct{ content, want string }{
		{"86a814f1-9f58-4992-8974-91a5537e344b", "86a814f1-9f58-4992-8974-91a5537e344b"},
		{"86a814f1\n", "86a814f1"},
		{" 86a814f1 \nignored", "86a814f1"},
		{"", ""},
		{"..", ""},
		{"../elsewhere", ""},
		{"/abs/path", ""},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, gpuDedupBaseFile), []byte(c.content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := baseOf(dir); got != c.want {
			t.Errorf("baseOf(%q) = %q, want %q", c.content, got, c.want)
		}
	}
	if got := baseOf(t.TempDir()); got != "" {
		t.Errorf("baseOf without the file = %q, want none", got)
	}
}

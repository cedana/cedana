package filesystem

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWithinRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "checkpoints")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{filepath.Join(root, "a"), outside} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(base, "alias")); err != nil {
		t.Fatal(err)
	}

	for path, ok := range map[string]bool{
		root:                                   true,
		filepath.Join(root, "a"):               true,
		filepath.Join(root, "a", "new", "one"): true, // not made yet
		filepath.Join(base, "alias", "a"):      true, // another name for the root
		"s3://bucket/a":                        true,
		outside:                                false,
		root + "-other":                        false,
		filepath.Join(root, "..", "outside"):   false,
		filepath.Join(root, "link"):            false, // leads out
		filepath.Join(root, "link", "new"):     false,
		"relative/path":                        false,
		"":                                     false,
	} {
		if err := within(root, path); (err == nil) != ok {
			t.Errorf("within(root, %q) = %v, want allowed=%v", path, err, ok)
		}
	}
	if err := within("", outside); err != nil {
		t.Errorf("with no root every path is allowed, got %v", err)
	}
	if err := within(filepath.Join(base, "missing"), root); err == nil {
		t.Error("a root that does not exist allows nothing")
	}
}

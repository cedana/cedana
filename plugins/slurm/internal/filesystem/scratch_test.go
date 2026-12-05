//go:build linux

package filesystem

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	slurm_keys "github.com/cedana/cedana/plugins/slurm/pkg/keys"
	"github.com/spf13/afero"
)

func TestSaveLoadScratchDirs(t *testing.T) {
	dumpFs := afero.NewMemMapFs()

	dirs, err := loadScratchDirs(dumpFs)
	if err != nil || dirs != nil {
		t.Fatalf("no manifest: got %v, %v; want nothing", dirs, err)
	}

	want := []scratchDir{{
		Pattern: "/scratch/slurm-%j",
		Paths:   []string{"/scratch/slurm-3", "/scratch/slurm-2", "/scratch/slurm-1"},
		Archive: "scratch_dir-0.tar",
	}}
	if err := saveScratchDirs(dumpFs, want); err != nil {
		t.Fatal(err)
	}
	got, err := loadScratchDirs(dumpFs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || strings.Join(got[0].Paths, ",") != strings.Join(want[0].Paths, ",") || got[0].Pattern != want[0].Pattern {
		t.Fatalf("round trip: got %+v, want %+v", got, want)
	}

	for name, manifest := range map[string]scratchDirs{
		"newer version":   {Version: SCRATCH_DIRS_VERSION + 1, Dirs: want},
		"invalid pattern": {Version: SCRATCH_DIRS_VERSION, Dirs: []scratchDir{{Pattern: "scratch/%j", Paths: []string{"scratch/1"}}}},
		"no paths":        {Version: SCRATCH_DIRS_VERSION, Dirs: []scratchDir{{Pattern: "/scratch/%j"}}},
	} {
		data, _ := json.Marshal(manifest)
		if err := afero.WriteFile(dumpFs, SCRATCH_DIRS_FILE, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := loadScratchDirs(dumpFs); err == nil {
			t.Errorf("%s: loaded, want an error", name)
		}
	}
}

func TestCheckRestorable(t *testing.T) {
	// The test process stands for the job: paths in its view are paths here
	pid, uid := uint32(os.Getpid()), uint32(os.Getuid())
	parent := t.TempDir()
	pattern := filepath.Join(parent, "slurm-%j")
	current := expandPattern(pattern, 3)
	if err := os.Mkdir(current, 0o700); err != nil {
		t.Fatal(err)
	}
	patterns := []string{pattern}
	sameID := scratchDir{Pattern: pattern, Paths: []string{current}}

	if err := checkRestorable(sameID, patterns, pid, 3, uid, nil); err != nil {
		t.Errorf("same job ID: %v", err)
	}
	if err := os.WriteFile(filepath.Join(current, "left"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkRestorable(sameID, patterns, pid, 3, uid, nil); err != nil {
		t.Errorf("same job ID, with something left in it (replaced on restore): %v", err)
	}
	if err := checkRestorable(sameID, nil, pid, 3, uid, nil); err == nil {
		t.Error("pattern not configured: restorable, want an error")
	}
	if err := checkRestorable(sameID, patterns, pid, 4, uid, nil); err == nil || !strings.Contains(err.Error(), "has no") {
		t.Errorf("job without the directory: %v, want an error", err)
	}
	if err := checkRestorable(sameID, patterns, pid, 3, uid+1, nil); err == nil {
		t.Error("directory of another user: restorable, want an error")
	}

	// What the restore reads the checkpoint from can't be in a directory it empties
	staging := filepath.Join(current, "restore-1")
	for _, keep := range []string{current, staging, filepath.Join(staging, "missing", "deeper")} {
		if err := checkRestorable(sameID, patterns, pid, 3, uid, []string{keep}); err == nil || !strings.Contains(err.Error(), "empties") {
			t.Errorf("checkpoint read from %s: %v, want an error", keep, err)
		}
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(current, link); err != nil {
		t.Fatal(err)
	}
	if err := checkRestorable(sameID, patterns, pid, 3, uid, []string{filepath.Join(link, "restore-1")}); err == nil {
		t.Error("checkpoint read from the directory through a symlink: restorable, want an error")
	}
	os.Remove(link)
	if err := checkRestorable(sameID, patterns, pid, 3, uid, []string{parent, os.TempDir(), current + "-other"}); err != nil {
		t.Errorf("checkpoint read from outside the directory: %v", err)
	}

	// From an earlier job ID: needs the plugin's view of the parent, which a test directory isn't
	fromEarlier := scratchDir{Pattern: pattern, Paths: []string{expandPattern(pattern, 2), expandPattern(pattern, 1)}}
	if err := checkRestorable(fromEarlier, patterns, pid, 3, uid, nil); err == nil || !strings.Contains(err.Error(), "scratch=") {
		t.Errorf("earlier paths without a view: %v, want an error naming scratch=", err)
	}
	if err := checkRestorable(scratchDir{Pattern: pattern, Paths: []string{"/elsewhere/slurm-1"}}, patterns, pid, 3, uid, nil); err == nil {
		t.Error("path not matching the pattern: restorable, want an error")
	}
	if err := os.Mkdir(expandPattern(pattern, 1), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkRestorable(fromEarlier, patterns, pid, 3, uid, nil); err == nil || !strings.Contains(err.Error(), "already taken") {
		t.Errorf("earlier path taken: %v, want an error", err)
	}
}

func TestPathsOfWithoutView(t *testing.T) {
	parent := t.TempDir()
	pattern := filepath.Join(parent, "slurm-%j")
	current := expandPattern(pattern, 2)
	if err := os.Mkdir(current, 0o700); err != nil {
		t.Fatal(err)
	}
	// Without the plugin's view, a symlink in the parent is the site's or a user's, not an
	// earlier path
	if err := os.Symlink(current, expandPattern(pattern, 1)); err != nil {
		t.Fatal(err)
	}
	paths, err := pathsOf(uint32(os.Getpid()), pattern, current)
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || paths[0] != current {
		t.Errorf("pathsOf = %v, want only %s", paths, current)
	}
}

func TestScratchRules(t *testing.T) {
	dir := t.TempDir()
	uid := uint32(os.Getuid())
	for _, name := range []string{"results.dat", ".cedana-notes", "restore-5"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("mine"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, ".cedana-123/staging"), 0o755); err != nil {
		t.Fatal(err)
	}

	stat := func(rel string) os.FileInfo {
		t.Helper()
		info, err := os.Lstat(filepath.Join(dir, rel))
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	others := 0
	rules := scratchRules(uid, nil, &others)
	// The job's own, including names like Cedana's that aren't Cedana's directories
	for _, rel := range []string{"results.dat", ".cedana-notes", "restore-5"} {
		if rules(rel, stat(rel)) {
			t.Errorf("%s left out, want it kept", rel)
		}
	}
	// Cedana's working directory
	if !rules(".cedana-123", stat(".cedana-123")) {
		t.Error(".cedana-123 kept, want it left out")
	}
	// Another user's: stood for by the same file, judged for another uid
	if !scratchRules(uid+1, nil, &others)("results.dat", stat("results.dat")) || others != 1 {
		t.Errorf("another user's file kept, or not counted (%d)", others)
	}
}

func TestEmptyDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub/deeper"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub/deeper/f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A symlink in it to elsewhere: removed, never followed
	outside := filepath.Join(t.TempDir(), "keep")
	if err := os.WriteFile(outside, []byte("not ours"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	if err := emptyDir(dir); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("%d entries left", len(entries))
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "not ours" {
		t.Errorf("what the symlink led to was touched: %q, %v", data, err)
	}
	if err := emptyDir(dir); err != nil {
		t.Errorf("already empty: %v", err)
	}
}

// Another user, in a directory writable by others, plants a symlink by a name the archive has:
// extraction replaces the link, and what it leads to is untouched
func TestExtractIntoPlantedSymlink(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	content := []byte("from the checkpoint")
	tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0o777})
	tw.WriteHeader(&tar.Header{Name: "results.dat", Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(content))})
	tw.Write(content)
	tw.Close()

	dir := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("the victim's"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, "results.dat")); err != nil {
		t.Fatal(err)
	}

	if err := extractDir(&buf, dir); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(victim); string(data) != "the victim's" {
		t.Errorf("the symlink's target was written: %q", data)
	}
	if info, err := os.Lstat(filepath.Join(dir, "results.dat")); err != nil || !info.Mode().IsRegular() {
		t.Errorf("results.dat is not the checkpoint's regular file: %v, %v", info, err)
	}
}

func TestRestoreReads(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ckpt.tar"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for path, want := range map[string][]string{
		"":                             {os.TempDir()},
		"cedana://ckpt.tar":            {os.TempDir()},                                 // not on this node
		"missing.tar":                  {os.TempDir()},                                 // not here
		"ckpt.tar":                     {os.TempDir(), filepath.Join(dir, "ckpt.tar")}, // from the working directory
		filepath.Join(dir, "ckpt.tar"): {os.TempDir(), filepath.Join(dir, "ckpt.tar")},
	} {
		if got := restoreReads(path); !slices.Equal(got, want) {
			t.Errorf("restoreReads(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestScratchSettings(t *testing.T) {
	if s := scratchSettings(context.Background()); len(s.Patterns) != 0 || s.MaxSize != SCRATCH_DIRS_MAX_SIZE {
		t.Errorf("none: got %+v, want no patterns and the default cap", s)
	}
	ctx := context.WithValue(context.Background(), slurm_keys.SCRATCH_CONTEXT_KEY,
		ScratchSettings{Patterns: []string{"/scratch/slurm-%j"}, MaxSize: 16})
	if s := scratchSettings(ctx); !slices.Equal(s.Patterns, []string{"/scratch/slurm-%j"}) || s.MaxSize != 16 {
		t.Errorf("from the flags: got %+v", s)
	}
}

func TestValidateScratchDir(t *testing.T) {
	for _, ok := range []string{"/scratch/slurm-%j", "/scratch/%j.d", "/vast/scratch/u/%j-work"} {
		if err := ValidateScratchDir(ok); err != nil {
			t.Errorf("%q: %v, want valid", ok, err)
		}
	}
	for _, bad := range []string{
		"scratch/slurm-%j",     // relative
		"/scratch/../slurm-%j", // not clean
		"/scratch/slurm-%j/",   // not clean
		"/scratch/slurm",       // no %j
		"/scratch/%j/data",     // %j not in the last component
		"/scratch/%j-%j",       // twice
		"/scratch/%u-%j",       // another '%'
	} {
		if err := ValidateScratchDir(bad); err == nil {
			t.Errorf("%q: valid, want an error", bad)
		}
	}
}

func TestPatternMatches(t *testing.T) {
	for _, c := range []struct {
		pattern, path string
		want          bool
	}{
		{"/scratch/slurm-%j", "/scratch/slurm-12", true},
		{"/scratch/slurm-%j", "/scratch/slurm-", false},
		{"/scratch/slurm-%j", "/scratch/slurm-12x", false},
		{"/scratch/slurm-%j", "/scratch/slurm-1/2", false},
		{"/scratch/slurm-%j", "/other/slurm-12", false},
		{"/scratch/slurm-%j", "/scratch/slurm-../x", false},
		{"/scratch/job-%j.d", "/scratch/job-7.d", true},
		{"/scratch/job-%j.d", "/scratch/job-7", false},
		{"/scratch/%j", "/scratch/42", true},
	} {
		if got := patternMatches(c.pattern, c.path); got != c.want {
			t.Errorf("patternMatches(%q, %q) = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
	if got := expandPattern("/scratch/slurm-%j", 31); got != "/scratch/slurm-31" {
		t.Errorf("expandPattern = %q", got)
	}
}

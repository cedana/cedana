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

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	slurmpb "buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/slurm"
	"github.com/cedana/cedana/pkg/types"
	"github.com/spf13/afero"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSaveLoadScratchManifest(t *testing.T) {
	dumpFs := afero.NewMemMapFs()

	m, err := loadScratchManifest(dumpFs)
	if err != nil || m != nil {
		t.Fatalf("no manifest: got %v, %v; want nothing", m, err)
	}

	want := scratchManifest{Version: SCRATCH_DIR_VERSION, Pattern: "/scratch/slurm-%j", JobIDs: []uint32{3, 2, 1}}
	if err := saveScratchManifest(dumpFs, want); err != nil {
		t.Fatal(err)
	}
	got, err := loadScratchManifest(dumpFs)
	if err != nil {
		t.Fatal(err)
	}
	if got.Pattern != want.Pattern || !slices.Equal(got.JobIDs, want.JobIDs) {
		t.Fatalf("round trip: got %+v, want %+v", got, want)
	}

	for name, manifest := range map[string]scratchManifest{
		"newer version":   {Version: SCRATCH_DIR_VERSION + 1, Pattern: want.Pattern, JobIDs: want.JobIDs},
		"invalid pattern": {Version: SCRATCH_DIR_VERSION, Pattern: "scratch/%j", JobIDs: want.JobIDs},
		"no job IDs":      {Version: SCRATCH_DIR_VERSION, Pattern: want.Pattern},
		"repeated job ID": {Version: SCRATCH_DIR_VERSION, Pattern: want.Pattern, JobIDs: []uint32{3, 1, 3}},
	} {
		data, _ := json.Marshal(manifest)
		if err := afero.WriteFile(dumpFs, SCRATCH_DIR_FILE, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := loadScratchManifest(dumpFs); err == nil {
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
	sameID := scratchManifest{Pattern: pattern, JobIDs: []uint32{3}}

	if err := checkRestorable(sameID, pattern, pid, 3, uid, nil); err != nil {
		t.Errorf("same job ID: %v", err)
	}
	if err := os.WriteFile(filepath.Join(current, "left"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkRestorable(sameID, pattern, pid, 3, uid, nil); err != nil {
		t.Errorf("same job ID, with something left in it (replaced on restore): %v", err)
	}
	if err := checkRestorable(sameID, filepath.Join(parent, "job-%j"), pid, 3, uid, nil); err == nil {
		t.Error("another pattern in the request: restorable, want an error")
	}
	if err := checkRestorable(sameID, pattern, pid, 4, uid, nil); err == nil || !strings.Contains(err.Error(), "has no") {
		t.Errorf("job without the directory: %v, want an error", err)
	}
	if err := checkRestorable(sameID, pattern, pid, 3, uid+1, nil); err == nil {
		t.Error("directory of another user: restorable, want an error")
	}

	// What the restore reads the checkpoint from can't be in a directory it empties
	staging := filepath.Join(current, "restore-1")
	for _, keep := range []string{current, staging, filepath.Join(staging, "missing", "deeper")} {
		if err := checkRestorable(sameID, pattern, pid, 3, uid, []string{keep}); err == nil || !strings.Contains(err.Error(), "empties") {
			t.Errorf("checkpoint read from %s: %v, want an error", keep, err)
		}
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(current, link); err != nil {
		t.Fatal(err)
	}
	if err := checkRestorable(sameID, pattern, pid, 3, uid, []string{filepath.Join(link, "restore-1")}); err == nil {
		t.Error("checkpoint read from the directory through a symlink: restorable, want an error")
	}
	os.Remove(link)
	if err := checkRestorable(sameID, pattern, pid, 3, uid, []string{parent, os.TempDir(), current + "-other"}); err != nil {
		t.Errorf("checkpoint read from outside the directory: %v", err)
	}

	// A symlink on the way: the directory would be found by another path than the mounts' one
	linkedParent := filepath.Join(t.TempDir(), "scratch")
	if err := os.Symlink(parent, linkedParent); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(linkedParent, "slurm-%j")
	if err := checkRestorable(scratchManifest{Pattern: linked, JobIDs: []uint32{3}}, linked, pid, 3, uid, nil); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("parent through a symlink: %v, want an error naming the symlink", err)
	}

	// From earlier job IDs: needs the plugin's view of the parent, which a test directory isn't
	fromEarlier := scratchManifest{Pattern: pattern, JobIDs: []uint32{2, 1}}
	if err := checkRestorable(fromEarlier, pattern, pid, 3, uid, nil); err == nil || !strings.Contains(err.Error(), "scratch_dir=") {
		t.Errorf("earlier job IDs without a view: %v, want an error naming scratch_dir=", err)
	}
	if err := os.Mkdir(expandPattern(pattern, 1), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkRestorable(fromEarlier, pattern, pid, 3, uid, nil); err == nil || !strings.Contains(err.Error(), "already taken") {
		t.Errorf("earlier path taken: %v, want an error", err)
	}
}

// A file where the job's directory should be: the dump refuses what its restore would, and goes
// no further
func TestDumpRefusesWhatRestoreWould(t *testing.T) {
	pattern := filepath.Join(t.TempDir(), "slurm-%j")
	if err := os.WriteFile(expandPattern(pattern, 3), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	called := false
	next := func(context.Context, types.Opts, *daemon.DumpResp, *daemon.DumpReq) (func() <-chan int, error) {
		called = true
		return nil, nil
	}
	req := &daemon.DumpReq{Details: &daemon.Details{Slurm: &slurmpb.Slurm{
		PID: uint32(os.Getpid()), JobID: 3, ScratchDir: pattern,
	}}}
	_, err := DumpScratchDir(next)(context.Background(), types.Opts{}, &daemon.DumpResp{}, req)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "not a directory of the job's user") || called {
		t.Errorf("dump of a file as the directory: %v (went on: %v), want FailedPrecondition naming the directory's owner check", err, called)
	}
}

func TestKnownJobIDsWithoutView(t *testing.T) {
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
	ids, err := knownJobIDs(uint32(os.Getpid()), pattern, current, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, []uint32{2}) {
		t.Errorf("knownJobIDs = %v, want only 2", ids)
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
	uid, gid := os.Getuid(), os.Getgid() // owned by whoever runs the test, so it needs no root
	tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0o777, Uid: uid, Gid: gid})
	tw.WriteHeader(&tar.Header{Name: "results.dat", Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(content)), Uid: uid, Gid: gid})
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

func TestValidateScratchDir(t *testing.T) {
	for _, ok := range []string{"/scratch/slurm-%j", "/scratch/%j.d", "/vast/scratch/u/%j-work"} {
		if err := validateScratchDir(ok); err != nil {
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
		if err := validateScratchDir(bad); err == nil {
			t.Errorf("%q: valid, want an error", bad)
		}
	}
}

func TestJobIDOf(t *testing.T) {
	for _, c := range []struct {
		pattern, name string
		want          uint32
		ok            bool
	}{
		{"/scratch/slurm-%j", "slurm-12", 12, true},
		{"/scratch/slurm-%j", "slurm-0", 0, true},
		{"/scratch/slurm-%j", "slurm-", 0, false},
		{"/scratch/slurm-%j", "slurm-12x", 0, false},
		{"/scratch/slurm-%j", "slurm-007", 0, false},        // not as expandPattern writes 7
		{"/scratch/slurm-%j", "slurm-+7", 0, false},         // not plain digits
		{"/scratch/slurm-%j", "slurm-4294967296", 0, false}, // more than 32 bits
		{"/scratch/slurm-%j", "job-12", 0, false},
		{"/scratch/job-%j.d", "job-7.d", 7, true},
		{"/scratch/job-%j.d", "job-7", 0, false},
		{"/scratch/%j", "42", 42, true},
	} {
		if got, ok := jobIDOf(c.pattern, c.name); got != c.want || ok != c.ok {
			t.Errorf("jobIDOf(%q, %q) = %d, %v; want %d, %v", c.pattern, c.name, got, ok, c.want, c.ok)
		}
	}
	if got := expandPattern("/scratch/slurm-%j", 31); got != "/scratch/slurm-31" {
		t.Errorf("expandPattern = %q", got)
	}
}

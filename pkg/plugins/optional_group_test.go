package plugins

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cedana/cedana/pkg/config"
)

func drainInstall(iCh chan int, mCh chan string, eCh chan error) (int, []string, []error) {
	var count int
	var msgs []string
	var errs []error
	for iCh != nil || mCh != nil || eCh != nil {
		select {
		case v, ok := <-iCh:
			if !ok {
				iCh = nil
				continue
			}
			count += v
		case m, ok := <-mCh:
			if !ok {
				mCh = nil
				continue
			}
			msgs = append(msgs, m)
		case e, ok := <-eCh:
			if !ok {
				eCh = nil
				continue
			}
			errs = append(errs, e)
		}
	}
	return count, msgs, errs
}

func writeFakeFile(t *testing.T, dir, name, content string, perm os.FileMode) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
}

// T11 (client half): LocalManager supports legacy 3-file slurm/wlm installs, 5-file installs
// with the optional "apptainer" helper group, rejects partial 1-of-2 optional groups, and
// cleans up stale optional helpers on 5->3 downgrade.
func TestSlurmWlmOptionalGroupLocalLifecycle(t *testing.T) {
	origBin, origLib := BinDir, LibDir
	t.Cleanup(func() { BinDir, LibDir = origBin, origLib })
	BinDir = t.TempDir()
	LibDir = t.TempDir()

	// 1. Legacy 3-file install succeeds.
	src3 := t.TempDir()
	writeFakeFile(t, src3, "cedana-slurm", "#!/bin/sh\necho v1.0.0\n", 0o755)
	writeFakeFile(t, src3, "cedana-slurm-task", "task-v1", 0o755)
	writeFakeFile(t, src3, "spank_cedana.so", "spank-v1", 0o644)

	m := &LocalManager{searchPath: src3, srcDir: map[string]string{}}
	cnt, _, errs := drainInstall(m.Install([]string{"slurm/wlm"}))
	if cnt != 1 || len(errs) != 0 {
		t.Fatalf("3-file install: cnt=%d errs=%v", cnt, errs)
	}
	if !m.IsInstalled("slurm/wlm") {
		t.Fatal("3-file slurm/wlm must report IsInstalled() == true")
	}
	if _, err := os.Stat(filepath.Join(BinDir, "cedana-apptainer-helper")); !os.IsNotExist(err) {
		t.Fatal("legacy 3-file install must not create cedana-apptainer-helper")
	}

	// 2. Partial (4-file, 1 of 2 optional helpers) source is rejected fail-closed.
	srcPartial := t.TempDir()
	writeFakeFile(t, srcPartial, "cedana-slurm", "#!/bin/sh\necho v2.0.0\n", 0o755)
	writeFakeFile(t, srcPartial, "cedana-slurm-task", "task-v2", 0o755)
	writeFakeFile(t, srcPartial, "spank_cedana.so", "spank-v2", 0o644)
	writeFakeFile(t, srcPartial, "cedana-apptainer-helper", "helper-v2", 0o755)
	// Intentionally missing libcedana-apptainer.so!

	mPartial := &LocalManager{searchPath: srcPartial, srcDir: map[string]string{}}
	cnt, _, errs = drainInstall(mPartial.Install([]string{"slurm/wlm"}))
	if cnt != 0 || len(errs) == 0 || !strings.Contains(errs[0].Error(), "incomplete optional group") {
		t.Fatalf("partial 4-file install must fail closed: cnt=%d errs=%v", cnt, errs)
	}

	// 3. Full 5-file upgrade installs both optional helpers atomically.
	src5 := t.TempDir()
	writeFakeFile(t, src5, "cedana-slurm", "#!/bin/sh\necho v2.0.0\n", 0o755)
	writeFakeFile(t, src5, "cedana-slurm-task", "task-v2", 0o755)
	writeFakeFile(t, src5, "spank_cedana.so", "spank-v2", 0o644)
	writeFakeFile(t, src5, "cedana-apptainer-helper", "helper-v2", 0o755)
	writeFakeFile(t, src5, "libcedana-apptainer.so", "hook-v2", 0o644)

	m5 := &LocalManager{searchPath: src5, srcDir: map[string]string{}}
	cnt, _, errs = drainInstall(m5.Install([]string{"slurm/wlm"}))
	if cnt != 1 || len(errs) != 0 {
		t.Fatalf("5-file upgrade: cnt=%d errs=%v", cnt, errs)
	}
	if _, err := os.Stat(filepath.Join(BinDir, "cedana-apptainer-helper")); err != nil {
		t.Fatalf("expected cedana-apptainer-helper installed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(LibDir, "libcedana-apptainer.so")); err != nil {
		t.Fatalf("expected libcedana-apptainer.so installed: %v", err)
	}

	// 4. 5->3 downgrade cleans up stale optional helpers!
	mDown := &LocalManager{searchPath: src3, srcDir: map[string]string{}}
	cnt, _, errs = drainInstall(mDown.Install([]string{"slurm/wlm"}))
	if cnt != 1 || len(errs) != 0 {
		t.Fatalf("5->3 downgrade: cnt=%d errs=%v", cnt, errs)
	}
	if _, err := os.Stat(filepath.Join(BinDir, "cedana-apptainer-helper")); !os.IsNotExist(err) {
		t.Fatalf("5->3 downgrade left stale cedana-apptainer-helper behind")
	}
	if _, err := os.Stat(filepath.Join(LibDir, "libcedana-apptainer.so")); !os.IsNotExist(err) {
		t.Fatalf("5->3 downgrade left stale libcedana-apptainer.so behind")
	}

	// 5. Remove on a 3-file install succeeds without failing on absent optional helpers.
	cnt, _, errs = drainInstall(mDown.Remove([]string{"slurm/wlm"}))
	if cnt != 1 || len(errs) != 0 {
		t.Fatalf("3-file remove: cnt=%d errs=%v", cnt, errs)
	}

	// 6. Multi-directory local_search_path (e.g. legacy 3-file dir before complete 5-file dir,
	// or split libDir:binDir) installs every discovered file from its exact source path.
	mMulti := &LocalManager{searchPath: src3 + ":" + src5, srcDir: map[string]string{}}
	cnt, _, errs = drainInstall(mMulti.Install([]string{"slurm/wlm"}))
	if cnt != 1 || len(errs) != 0 {
		t.Fatalf("multi-dir searchPath install: cnt=%d errs=%v", cnt, errs)
	}
	if _, err := os.Stat(filepath.Join(BinDir, "cedana-apptainer-helper")); err != nil {
		t.Fatalf("expected cedana-apptainer-helper from second searchPath dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(LibDir, "libcedana-apptainer.so")); err != nil {
		t.Fatalf("expected libcedana-apptainer.so from second searchPath dir: %v", err)
	}
}

// T11 (client half): PropagatorManager download rejects 1-of-2 partial optional helper responses
// while accepting both 200 (5-file) and both 404 (legacy 3-file).
func TestPropagatorDownloadOptionalGroupAllOrNone(t *testing.T) {
	origBin, origLib := BinDir, LibDir
	t.Cleanup(func() { BinDir, LibDir = origBin, origLib })
	BinDir = t.TempDir()
	LibDir = t.TempDir()

	serveFiles := map[string]string{
		"cedana-slurm":            "#!/bin/sh\necho v2.0.0\n",
		"cedana-slurm-task":       "task-v2",
		"spank_cedana.so":         "spank-v2",
		"cedana-apptainer-helper": "helper-v2",
		// libcedana-apptainer.so intentionally returns 404 to test partial rejection!
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if idx := strings.Index(r.URL.Path, "/plugins/download/"); idx >= 0 {
			name := r.URL.Path[idx+len("/plugins/download/"):]
			if body, ok := serveFiles[name]; ok {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(body))
				return
			}
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/plugins") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"name":"slurm/wlm","latest_version":"v2.0.0-slurm-26-05-4-1","size":100,"binaries":[{"name":"cedana-slurm","checksum":"1111"},{"name":"cedana-slurm-task","checksum":"2222"}],"libraries":[{"name":"spank_cedana.so","checksum":"3333"}]}]`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	pm := NewPropagatorManager(config.Connection{URL: srv.URL, AuthToken: "test"}, "v1.0.0")
	pm.downloadDir = t.TempDir()
	pm.LocalManager.searchPath = ""

	// Case A: 1 of 2 optional helpers returns 200 and 1 returns 404 -> must reject!
	cnt, _, errs := drainInstall(pm.Install([]string{"slurm/wlm"}))
	if cnt != 0 || len(errs) == 0 || !strings.Contains(errs[0].Error(), "partially available") {
		t.Fatalf("partial propagator download must fail closed: cnt=%d errs=%v", cnt, errs)
	}
	if _, err := os.Stat(filepath.Join(pm.downloadDir, "cedana-apptainer-helper")); !os.IsNotExist(err) {
		t.Fatal("partial optional download must be cleaned from downloadDir")
	}

	// Case B: both optional helpers return 404 (legacy 3-file release) -> succeeds!
	delete(serveFiles, "cedana-apptainer-helper")
	pm.downloadDir = t.TempDir()
	pm.LocalManager.searchPath = ""
	cnt, _, errs = drainInstall(pm.Install([]string{"slurm/wlm"}))
	if cnt != 1 || len(errs) != 0 {
		t.Fatalf("legacy 3-file propagator download must succeed: cnt=%d errs=%v", cnt, errs)
	}
	if _, err := os.Stat(filepath.Join(BinDir, "cedana-slurm")); err != nil {
		t.Fatalf("expected cedana-slurm installed: %v", err)
	}
}

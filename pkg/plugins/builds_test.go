package plugins

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func controllerOf(version string) string { return "#!/bin/sh\necho " + version + "\n" }

// gpuRegistry serves one GPU build at v1.0.0, which put changes.
func gpuRegistry(t *testing.T) (m *RegistryManager, put func(library, version string)) {
	files := map[string]string{}
	var names []string
	return testRegistry(t, files, nil, &names), func(library, version string) {
		files["libcedana-gpu.so"], files["cedana-gpu-controller"] = library, controllerOf(version)
	}
}

func mustInstall(t *testing.T, m *RegistryManager) *Plugin {
	t.Helper()
	m.LocalManager.searchPath, m.downloadDir = "", t.TempDir() // as a new process has it
	if _, errs := install(m, "gpu"); len(errs) != 0 {
		t.Fatal(errs)
	}
	return m.Get("gpu")
}

func content(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Error(err)
	}
	return string(data)
}

// What a workload was given stays the same files, whichever build is installed after it started
func TestInstallKeepsBuilds(t *testing.T) {
	m, put := gpuRegistry(t)
	library, controller := filepath.Join(LibDir, "libcedana-gpu.so"), filepath.Join(BinDir, "cedana-gpu-controller")

	// Installed by a release that kept no builds
	os.WriteFile(library, []byte("one"), 0o644)
	os.WriteFile(controller, []byte(controllerOf("v1.0.0")), 0o755)
	mounted, err := os.Stat(library)
	if err != nil {
		t.Fatal(err)
	}
	before := m.Get("gpu")
	if before.LibraryPaths()[0] != library {
		t.Errorf("a build without a directory is at %s", before.LibraryPaths()[0])
	}

	put("one", "v1.0.0") // the same build: nothing to install, and still it is kept
	one := mustInstall(t, m)
	if now, err := os.Stat(one.LibraryPaths()[0]); err != nil || !os.SameFile(mounted, now) || one.LibraryPaths()[0] == library {
		t.Errorf("the files installed were not moved to a directory of their build: %v %v", one.LibraryPaths(), err)
	}

	put("two", "v1.0.0") // of the same version, as a branch's builds are
	two := mustInstall(t, m)
	if one.Build() == two.Build() || content(t, one.LibraryPaths()[0]) != "one" || content(t, two.LibraryPaths()[0]) != "two" || content(t, library) != "two" {
		t.Errorf("builds %s and %s, with the library at %v and %v", one.Build(), two.Build(), one.LibraryPaths(), two.LibraryPaths())
	}

	put("one", "v1.0.0") // and back
	if back := mustInstall(t, m); back.LibraryPaths()[0] != one.LibraryPaths()[0] || content(t, library) != "one" {
		t.Errorf("went back to %v, want %v", back.LibraryPaths(), one.LibraryPaths())
	}
	if got := m.Get("gpu").Builds(); len(got) != 2 {
		t.Errorf("builds = %v", got)
	}

	// An older release installs the same build over it, and its workloads run with that copy
	os.Remove(controller)
	os.WriteFile(controller, []byte(controllerOf("v1.0.0")), 0o755)
	running := filepath.Join(t.TempDir(), "exe") // /proc/<pid>/exe is the file, wherever it is now
	if err := os.Link(controller, running); err != nil {
		t.Fatal(err)
	}
	put("two", "v1.0.0")
	installed := mustInstall(t, m)
	if of := installed.BuildOf(running); of == nil || of.Build() != one.Build() || content(t, of.LibraryPaths()[0]) != "one" {
		t.Errorf("the workload's build = %+v, want %s", of, one.Build())
	}
	if content(t, one.LibraryPaths()[0]) != "one" || len(installed.Builds()) != 2 {
		t.Errorf("builds = %v", installed.Builds())
	}
	if of := installed.BuildOf("/bin/sh"); of != nil {
		t.Errorf("another program is of build %s", of.Build())
	}

	if removed, errs := wait(m.Remove([]string{"gpu"})); removed != 1 || len(errs) != 0 {
		t.Errorf("removed %d: %v", removed, errs)
	}
	if m.IsInstalled("gpu") || content(t, two.LibraryPaths()[0]) != "two" {
		t.Error("a plugin that is removed leaves its builds to the workloads that run")
	}
}

func TestUse(t *testing.T) {
	m, put := gpuRegistry(t)
	put("one", "v1.0.0")
	one := mustInstall(t, m)
	put("two", "v2.0.0")
	two := mustInstall(t, m)

	for _, c := range []struct{ version, build, want string }{
		{"v2.0.0", two.Build(), two.Build()},
		{"v1.0.0", one.Build(), one.Build()},
		{"v1.0.0", "", one.Build()}, // checkpoints from before builds were named
		{"v2.0.0", "", two.Build()},
		{"", "", two.Build()},
	} {
		used, release, err := two.Use(c.version, c.build)
		if err != nil || used.Build() != c.want {
			t.Errorf("use %q %q: %v, %v", c.version, c.build, used, err)
			continue
		}
		release()
	}

	// On a machine that never had it
	os.RemoveAll(filepath.Dir(one.LibraryPaths()[0]))
	if _, _, err := two.Use("v1.0.0", one.Build()); err == nil || !strings.Contains(err.Error(), "another build of that version") {
		t.Errorf("used what the registry has instead: %v", err)
	}
	if _, _, err := two.Use("v0.1.0", "../../etc"); err == nil {
		t.Error("used a build by a path")
	}
	put("one", "v1.0.0")
	used, release, err := two.Use("v1.0.0", one.Build())
	if err != nil || content(t, used.LibraryPaths()[0]) != "one" {
		t.Fatalf("not downloaded: %v", err)
	}
	release()
	if content(t, filepath.Join(LibDir, "libcedana-gpu.so")) != "two" {
		t.Error("a download for a restore changed the installed build")
	}
	if entries, _ := filepath.Glob(two.buildDir(NEW_BUILD + "*")); len(entries) != 0 {
		t.Errorf("left behind: %v", entries)
	}
}

// A replaced build is deleted once it is old and nothing uses it
func TestDeleteBuilds(t *testing.T) {
	m, put := gpuRegistry(t)
	put("one", "v1.0.0")
	one := mustInstall(t, m)
	next := func(library string) []string {
		put(library, "v1.0.0")
		return mustInstall(t, m).Builds()
	}
	age := func() {
		old := time.Now().Add(-BUILD_KEPT - time.Hour)
		if err := os.Chtimes(filepath.Join(filepath.Dir(one.LibraryPaths()[0]), BUILD_LOCK), old, old); err != nil {
			t.Fatal(err)
		}
	}

	if builds := next("two"); !slices.Contains(builds, one.Build()) {
		t.Error("deleted as soon as it was replaced")
	}
	age()
	held := HoldBuild(filepath.Dir(one.LibraryPaths()[0]))
	if held == nil {
		t.Skip("no file locks here")
	}
	if builds := next("three"); !slices.Contains(builds, one.Build()) {
		t.Error("deleted while in use")
	}
	held.Close()
	if builds := next("four"); slices.Contains(builds, one.Build()) || len(builds) != 3 {
		t.Errorf("builds = %v, want one gone", builds)
	}
	if held := HoldBuild(filepath.Dir(one.LibraryPaths()[0])); held != nil {
		t.Error("held a build that is gone")
	}
}

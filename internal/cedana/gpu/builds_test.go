package gpu

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/cedana/cedana/pkg/plugins"
)

// installedPlugin is a GPU plugin whose controller is a copy of sleep, for controllers that run
func installedPlugin(t *testing.T) plugins.Manager {
	t.Helper()
	libDir, binDir := plugins.LibDir, plugins.BinDir
	t.Cleanup(func() { plugins.LibDir, plugins.BinDir = libDir, binDir })
	plugins.LibDir, plugins.BinDir = t.TempDir(), t.TempDir()
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip(err)
	}
	program, err := os.ReadFile(sleep)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(plugins.LibDir, "libcedana-gpu.so"), []byte("library"), 0o644)
	os.WriteFile(filepath.Join(plugins.BinDir, CONTROLLER_PROCESS_NAME), program, 0o755)
	return plugins.NewLocalManager()
}

// A restored container has the controller where its image has it, not where the build is here
func TestBuildToRestore(t *testing.T) {
	installed := installedPlugin(t).Get("gpu")
	dump := &daemon.Manifest{Parts: map[string]*daemon.Part{
		"gpu": {Version: installed.Version, Facts: map[string]*daemon.Fact{manifest.FactBuild: {Values: []string{installed.Build()}}}},
	}}
	controller := &daemon.Mount{MountPoint: "/usr/local/bin/" + CONTROLLER_PROCESS_NAME}
	for _, c := range []struct {
		name, shm, want string
	}{
		{"container", "/dev/shm/cedana-gpu.container", controller.MountPoint},
		{"process, on a host with such a container", "/rootfs/dev/shm/cedana-gpu.container", installed.BinaryPaths()[0]},
		{"process, whose controller mounts its own directory", "/dev/shm/cedana-gpu.1.misc", installed.BinaryPaths()[0]},
	} {
		build, release, err := buildToRestore(installed, dump, &daemon.ProcessState{Mounts: []*daemon.Mount{{MountPoint: c.shm}, controller}})
		if err != nil {
			t.Fatal(err)
		}
		release()
		if build.ControllerPath != c.want || build.Controller() != installed.BinaryPaths()[0] {
			t.Errorf("%s: controller %s at %s, want it at %s", c.name, build.Controller(), build.ControllerPath, c.want)
		}
	}
}

// A workload gets a controller of the build it runs with, and is dumped as of that build
func TestControllerBuild(t *testing.T) {
	manager := &ManagerSimple{plugins: installedPlugin(t)}
	installed := manager.plugins.Get("gpu")
	cmd := exec.Command(installed.BinaryPaths()[0], "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	c := &controller{ID: "id", PID: uint32(cmd.Process.Pid)}
	manager.controllers.Store("id", c)

	if build, err := manager.Build("id"); err != nil || build.Build() != installed.Build() || build.ControllerPath != installed.BinaryPaths()[0] {
		t.Errorf("build = %+v, %v", build, err)
	}
	if !c.runs(Build{Plugin: installed}) || !c.runs(Build{installed, installed.BinaryPaths()[0]}) || c.runs(Build{installed, "/elsewhere"}) {
		t.Error("a controller serves its build, from the path it runs from")
	}

	// Replaced by something that doesn't keep builds
	os.Remove(installed.BinaryPaths()[0])
	os.WriteFile(installed.BinaryPaths()[0], []byte("another"), 0o755)
	if c.runs(Build{Plugin: installed}) {
		t.Error("a controller of a replaced build serves the new one")
	}
	if build, err := manager.Build("id"); err == nil {
		t.Errorf("found build %s, which is gone", build.Build())
	}
}

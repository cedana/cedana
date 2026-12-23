package gpu

// The interception library and the GPU controller share objects in memory, laid out as their build
// has them. So a workload runs with one build of the GPU plugin for its whole life, also after
// another is installed, and is restored with that one.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/utils"
)

// Build is the build of the GPU plugin that a workload runs with.
type Build struct {
	*plugins.Plugin

	// ControllerPath is the path the controller runs from. It starts the workers of a container in
	// the container, by that same path, so the container must have it there.
	ControllerPath string
}

func (b Build) Controller() string { return b.BinaryPaths()[0] }
func (b Build) Library() string    { return b.LibraryPaths()[0] }

// Build returns the build that a controller runs.
func (m *ManagerSimple) Build(id string) (Build, error) {
	controller := m.controllers.Get(id)
	if controller == nil {
		return Build{}, fmt.Errorf("GPU controller %s not found", id)
	}
	exe := controller.exe()
	path, err := os.Readlink(exe)
	if err != nil {
		return Build{}, err
	}
	build := m.plugins.Get("gpu").BuildOf(exe)
	if build == nil {
		return Build{}, fmt.Errorf("the build of the GPU plugin that the workload runs with (%s) is not on this machine anymore", path)
	}
	return Build{build, path}, nil
}

// buildToRestore returns the build that the dumped workload runs with, held until release is called.
// installed is the one installed.
func buildToRestore(installed *plugins.Plugin, dump *daemon.Manifest, state *daemon.ProcessState) (build Build, release func(), err error) {
	part := dump.GetParts()["gpu"]
	var name string
	if values := part.GetFacts()[manifest.FactBuild].GetValues(); len(values) > 0 {
		name = values[0]
	}
	plugin, release, err := installed.Use(part.GetVersion(), name)
	if err != nil {
		return build, nil, err
	}
	build = Build{plugin, plugin.BinaryPaths()[0]}
	if inContainer(state) {
		// Where the image has it, which for a container from before builds were kept is where the
		// installed one is
		utils.WalkTree(state, "Mounts", "Children", func(m *daemon.Mount) bool {
			if filepath.Base(m.MountPoint) == CONTROLLER_PROCESS_NAME {
				build.ControllerPath = m.MountPoint
			}
			return true
		})
	}
	return build, release, nil
}

// Anchored, as a process shares the host's mounts, which may include another container's shm bind
// mount under its rootfs (e.g. /tmp/rootfs/dev/shm/cedana-gpu.container)
var shmFileRegex = regexp.MustCompile("^" + CONTROLLER_SHM_FILE_PATTERN)

// inContainer is whether the dump is of a container: the shm file is mounted at its own path (not
// the controller's directory next to it, which its own tmpfs may have mounted).
func inContainer(state *daemon.ProcessState) (container bool) {
	utils.WalkTree(state, "Mounts", "Children", func(m *daemon.Mount) bool {
		container = container || (shmFileRegex.MatchString(m.MountPoint) && !strings.HasSuffix(m.MountPoint, ".misc"))
		return !container
	})
	return container
}

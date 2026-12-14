package cgroups

// Helpers for the cgroups of a process: the processes of a cgroup tree and the freezer state.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

var MOUNT = "/sys/fs/cgroup"

// Procs returns the PIDs of the cgroup at root and of its sub-cgroups
func Procs(root string) ([]int, error) {
	seen := map[int]bool{}
	var pids []int
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path != root && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.IsDir() {
			return nil
		}
		data, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
		if err != nil {
			if path != root && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		for _, field := range strings.Fields(string(data)) {
			if pid, err := strconv.Atoi(field); err == nil && !seen[pid] {
				seen[pid] = true
				pids = append(pids, pid)
			}
		}
		return nil
	})
	return pids, err
}

// Frozen tells whether the cgroup of pid is frozen, on cgroup v2 or by the v1 freezer
func Frozen(pid uint32) bool {
	if pid == 0 {
		return false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return false
	}

	var fsStat unix.Statfs_t
	unified := unix.Statfs(MOUNT, &fsStat) == nil && fsStat.Type == unix.CGROUP2_SUPER_MAGIC

	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		switch {
		case unified && parts[0] == "0" && parts[1] == "":
			events, err := os.ReadFile(filepath.Join(MOUNT, parts[2], "cgroup.events"))
			return err == nil && strings.Contains(string(events), "frozen 1")
		case !unified && hasController(parts[1], "freezer"):
			state, err := os.ReadFile(filepath.Join(MOUNT, "freezer", parts[2], "freezer.state"))
			return err == nil && strings.TrimSpace(string(state)) != "THAWED"
		}
	}
	return false
}

func hasController(list, name string) bool {
	return slices.Contains(strings.Split(list, ","), name)
}

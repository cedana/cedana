package plugins

// Implements a local plugin manager that searches for installable plugins from local paths.

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/style"
	"github.com/cedana/cedana/pkg/utils"
	"golang.org/x/sys/unix"
)

var searchPath = config.Global.Plugins.LocalSearchPath

type LocalManager struct {
	searchPath string
	srcDir     map[string]string // map of plugin name to source directory
}

func NewLocalManager() *LocalManager {
	wd, _ := os.Getwd()
	return &LocalManager{
		searchPath + ":" + wd, // add current working directory to search path
		make(map[string]string),
	}
}

func (m *LocalManager) Get(name string) *Plugin {
	for _, p := range Registry {
		if p.Name == name {
			p := p.clone()
			p.SyncInstalled()
			return &p
		}
	}

	return nil
}

func (m *LocalManager) Getf(format string, a ...any) *Plugin {
	return m.Get(fmt.Sprintf(format, a...))
}

func (m *LocalManager) IsInstalled(name string) bool {
	for _, p := range Registry {
		if p.Name == name {
			p := p.clone()
			p.SyncInstalled()
			return p.IsInstalled()
		}
	}

	return false
}

// List returns a list of plugins that are available.
// If filter is provided, only plugins with the specified names are returned.
func (m *LocalManager) List(latest bool, filter ...string) (list []Plugin, err error) {
	list = make([]Plugin, 0)

	set := make(map[string]bool)
	for _, name := range filter {
		nameOnly := strings.Split(strings.TrimSpace(name), "@")[0]
		set[nameOnly] = true
	}

	for _, p := range Registry {
		if p.Type == UNIMPLEMENTED {
			continue
		}
		if _, ok := set[p.Name]; len(set) > 0 && !ok {
			continue
		}

		p := p.clone()
		p.SyncInstalled()

		if !latest {
			list = append(list, p)
			continue
		}

		// search if plugin files available in search path
		found := 0
		dir := ""
		size := int64(0)
		var plublishedAt time.Time
		files := append(p.Libraries, p.Binaries...)
		var totalSum strings.Builder
		for _, file := range files {
			for path := range strings.SplitSeq(m.searchPath, ":") {
				var stat os.FileInfo
				if stat, err = os.Stat(filepath.Join(path, file.Name)); err != nil || stat.IsDir() {
					continue
				}
				dir = path
				found += 1
				size += stat.Size()
				plublishedAt = stat.ModTime()
				sum, _ := utils.FileCRC32Sum(filepath.Join(path, file.Name))
				totalSum.WriteString(sum)
				break
			}
		}

		if found == len(files) {
			m.srcDir[p.Name] = dir
			p.AvailableVersion = "local"
			switch p.Status {
			case INSTALLED, OUTDATED:
				if p.Checksum() != totalSum.String() {
					p.Status = OUTDATED
				} else {
					p.Status = INSTALLED
					p.Version = p.AvailableVersion
				}
			case UNKNOWN:
				p.Status = AVAILABLE
			}
			if p.Size == 0 {
				p.Size = size
			}
			p.PublishedAt = plublishedAt
		}

		list = append(list, p)
	}

	return list, nil
}

func (m *LocalManager) Install(names []string) (chan int, chan string, chan error) {
	installed := make(chan int)
	errs := make(chan error)
	msgs := make(chan string)

	go func() {
		defer close(installed)
		defer close(errs)
		defer close(msgs)

		list, err := m.List(true, names...)
		if err != nil {
			errs <- fmt.Errorf("failed to list plugins: %w", err)
			return
		}

		availableSet := make(map[string]*Plugin)
		for _, plugin := range list {
			availableSet[plugin.Name] = &plugin
		}

		for _, name := range names {
			name := strings.TrimSpace(name)
			if name == "" {
				continue
			}
			name = strings.Split(name, "@")[0] // ignore version specifier if any

			var plugin *Plugin
			var ok bool
			if plugin, ok = availableSet[name]; !ok {
				errs <- fmt.Errorf("Plugin %s is not available", name)
				continue
			}

			if plugin.Status == INSTALLED {
				msgs <- fmt.Sprintf("Plugin %s is already installed", name)
				continue
			} else if plugin.Status == AVAILABLE {
				msgs <- fmt.Sprintf("Installing plugin %s...", name)
			} else {
				msgs <- fmt.Sprintf("Updating plugin %s...", name)
			}

			// Copy the plugin files from the source directory to the installation directory
			srcDir := m.srcDir[name]
			var err error
			install := func(file Binary, dir string) {
				if err != nil { // none after one that failed, or the plugin would be of two versions
					return
				}
				src := filepath.Join(srcDir, file.Name)
				if s, e := os.Stat(src); e != nil || s.IsDir() {
					err = fmt.Errorf("no local plugin found")
					return
				}
				if file.InstallDir != "" {
					dir = file.InstallDir
					os.MkdirAll(dir, os.ModePerm)
				}
				// Whole, or not at all: what runs from the file that was there goes on with it
				dest := filepath.Join(dir, file.Name)
				e := utils.CopyFile(src, dest+".new")
				if e == nil && file.Caps {
					// Root does without them, and not all filesystems keep them
					capabilities, e := binaryCaps(dest + ".new")
					if e == nil {
						e = setFileCaps(dest+".new", capabilities...)
					}
					if e != nil {
						msgs <- fmt.Sprintf("Only root can use %s: %v", file.Name, e)
					}
				}
				if e == nil {
					e = os.Rename(dest+".new", dest)
				}
				if e != nil {
					os.Remove(dest + ".new")
					err = fmt.Errorf("failed to install %s: %w", name, e)
				}
			}
			for _, file := range plugin.Libraries {
				install(file, LibDir)
			}
			for _, file := range plugin.Binaries {
				install(file, BinDir)
			}
			if err != nil {
				errs <- err
				continue
			}

			if plugin.Status == AVAILABLE {
				msgs <- style.PositiveColors.Sprintf("Installed plugin %s", name)
			} else {
				msgs <- style.WarningColors.Sprintf("Updated plugin %s", name)
			}
			installed <- 1
		}
	}()

	return installed, msgs, errs
}

func (m *LocalManager) Remove(names []string) (chan int, chan string, chan error) {
	removed := make(chan int)
	errs := make(chan error)
	msgs := make(chan string)

	go func() {
		defer close(removed)
		defer close(errs)
		defer close(msgs)

		list, err := m.List(false)
		if err != nil {
			errs <- fmt.Errorf("failed to list plugins: %w", err)
			return
		}

		availableSet := make(map[string]*Plugin)
		for _, plugin := range list {
			availableSet[plugin.Name] = &plugin
		}

		for _, name := range names {
			name := strings.TrimSpace(name)
			if name == "" {
				continue
			}
			var err error
			var plugin *Plugin
			var ok bool
			if plugin, ok = availableSet[name]; !ok {
				errs <- fmt.Errorf("Plugin %s is not available", name)
				continue
			}
			if plugin.Status != INSTALLED {
				errs <- fmt.Errorf("Plugin %s is not installed", name)
				continue
			}

			msgs <- fmt.Sprintf("Removing %s...", name)

			// Remove the plugin files from the installation directory
			for _, file := range plugin.Libraries {
				var dest string
				if file.InstallDir != "" {
					dest = filepath.Join(file.InstallDir, file.Name)
				} else {
					dest = filepath.Join(LibDir, file.Name)
				}
				if e := os.Remove(dest); e != nil {
					err = fmt.Errorf("failed to remove %s: %w", name, e)
					break
				}
			}
			for _, file := range plugin.Binaries {
				var dest string
				if file.InstallDir != "" {
					dest = filepath.Join(file.InstallDir, file.Name)
				} else {
					dest = filepath.Join(BinDir, file.Name)
				}
				if e := os.Remove(dest); e != nil {
					err = fmt.Errorf("failed to remove %s: %w", name, e)
					break
				}
			}
			if err != nil {
				errs <- err
				continue
			}

			msgs <- style.WarningColors.Sprintf("Removed %s", name)
			removed <- 1
		}
	}()

	return removed, msgs, errs
}

// setFileCaps gives a file capabilities, which whoever runs it has by it (setcap's =ep).
func setFileCaps(path string, capabilities ...int) error {
	const revision2, effective = 0x02000000, 1 // linux/capability.h
	var permitted [2]uint32
	for _, c := range capabilities {
		permitted[c/32] |= 1 << (c % 32)
	}
	// struct vfs_cap_data: the permitted and the inheritable ones, 32 at a time
	data, err := binary.Append(nil, binary.LittleEndian, []uint32{revision2 | effective, permitted[0], 0, permitted[1], 0})
	if err != nil {
		return err
	}
	return unix.Setxattr(path, "security.capability", data, 0)
}

package plugins

// Implements a local plugin manager that searches for installable plugins from local paths.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/style"
	"github.com/cedana/cedana/pkg/utils"
)

var searchPath = config.Global.Plugins.LocalSearchPath

type LocalManager struct {
	searchPath   string
	srcDir       map[string]string            // map of plugin name to source directory
	srcFiles     map[string]map[string]string // plugin name -> file name -> exact discovered source path
	groupPresent map[string]map[string]bool   // plugin name -> optional group -> all members present
	partialErr   map[string]error             // plugin name -> error if optional group is partially present
}

func NewLocalManager() *LocalManager {
	wd, _ := os.Getwd()
	return &LocalManager{
		searchPath:   searchPath + ":" + wd, // add current working directory to search path
		srcDir:       make(map[string]string),
		srcFiles:     make(map[string]map[string]string),
		groupPresent: make(map[string]map[string]bool),
		partialErr:   make(map[string]error),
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
		reqTotal, reqFound := 0, 0
		dir := ""
		size := int64(0)
		var plublishedAt time.Time
		files := append(append([]Binary(nil), p.Libraries...), p.Binaries...)
		groupTotal := map[string]int{}
		groupFound := map[string]int{}
		filePaths := map[string]string{}
		var totalSum strings.Builder
		for _, file := range files {
			if file.OptionalGroup != "" {
				groupTotal[file.OptionalGroup]++
			} else {
				reqTotal++
			}
			for path := range strings.SplitSeq(m.searchPath, ":") {
				if path == "" {
					continue
				}
				fullPath := filepath.Join(path, file.Name)
				var stat os.FileInfo
				if stat, err = os.Stat(fullPath); err != nil || stat.IsDir() {
					continue
				}
				if dir == "" || file.OptionalGroup == "" {
					dir = path
				}
				filePaths[file.Name] = fullPath
				if file.OptionalGroup != "" {
					groupFound[file.OptionalGroup]++
				} else {
					reqFound++
				}
				size += stat.Size()
				plublishedAt = stat.ModTime()
				sum, _ := utils.FileCRC32Sum(fullPath)
				totalSum.WriteString(sum)
				break
			}
		}

		if m.srcFiles == nil {
			m.srcFiles = make(map[string]map[string]string)
		}
		if m.groupPresent == nil {
			m.groupPresent = make(map[string]map[string]bool)
		}
		if m.partialErr == nil {
			m.partialErr = make(map[string]error)
		}
		delete(m.partialErr, p.Name)
		m.groupPresent[p.Name] = make(map[string]bool)
		for grp, total := range groupTotal {
			f := groupFound[grp]
			if f == total {
				m.groupPresent[p.Name][grp] = true
			} else if f > 0 && f < total {
				m.partialErr[p.Name] = fmt.Errorf("plugin %s has incomplete optional group %q (%d/%d files present in %s)", p.Name, grp, f, total, dir)
			}
		}

		if reqFound == reqTotal && m.partialErr[p.Name] == nil {
			m.srcDir[p.Name] = dir
			m.srcFiles[p.Name] = filePaths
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
			errs <- fmt.Errorf("Failed to list plugins: %w", err)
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

			if perr := m.partialErr[name]; perr != nil {
				errs <- perr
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

			// Stage and atomically swap plugin files into the installation directory.
			// Optional groups that are absent in this version (e.g. 5->3 downgrade) have
			// any stale previously installed files removed cleanly.
			srcDir := m.srcDir[name]
			srcFiles := m.srcFiles[name]
			presentGroups := m.groupPresent[name]
			var err error
			installOne := func(file Binary, defaultDir string) error {
				var dest string
				if file.InstallDir != "" {
					os.MkdirAll(file.InstallDir, os.ModePerm)
					dest = filepath.Join(file.InstallDir, file.Name)
				} else {
					dest = filepath.Join(defaultDir, file.Name)
				}
				if file.OptionalGroup != "" && !presentGroups[file.OptionalGroup] {
					if rerr := os.Remove(dest); rerr != nil && !os.IsNotExist(rerr) {
						return fmt.Errorf("Failed to remove stale optional %s: %w", file.Name, rerr)
					}
					return nil
				}
				src := srcFiles[file.Name]
				if src == "" {
					src = filepath.Join(srcDir, file.Name)
				}
				if s, e := os.Stat(src); e != nil || os.IsNotExist(e) || s.IsDir() {
					return fmt.Errorf("No local plugin found")
				}
				tmpDest := filepath.Join(filepath.Dir(dest), fmt.Sprintf(".%s.cedana-tmp-%d", filepath.Base(dest), os.Getpid()))
				_ = os.Remove(tmpDest)
				if e := utils.CopyFile(src, tmpDest); e != nil {
					_ = os.Remove(tmpDest)
					return fmt.Errorf("Failed to install %s: %w", name, e)
				}
				if e := os.Rename(tmpDest, dest); e != nil {
					_ = os.Remove(tmpDest)
					return fmt.Errorf("Failed to swap %s: %w", name, e)
				}
				return nil
			}
			for _, file := range plugin.Libraries {
				if err = installOne(file, LibDir); err != nil {
					break
				}
			}
			if err == nil {
				for _, file := range plugin.Binaries {
					if err = installOne(file, BinDir); err != nil {
						break
					}
				}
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
			errs <- fmt.Errorf("Failed to list plugins: %w", err)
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
				if e := os.Remove(dest); e != nil && !(file.OptionalGroup != "" && os.IsNotExist(e)) {
					err = fmt.Errorf("Failed to remove %s: %w", name, e)
					break
				}
			}
			if err == nil {
				for _, file := range plugin.Binaries {
					var dest string
					if file.InstallDir != "" {
						dest = filepath.Join(file.InstallDir, file.Name)
					} else {
						dest = filepath.Join(BinDir, file.Name)
					}
					if e := os.Remove(dest); e != nil && !(file.OptionalGroup != "" && os.IsNotExist(e)) {
						err = fmt.Errorf("Failed to remove %s: %w", name, e)
						break
					}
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

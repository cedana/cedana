package plugins

// Defines the plugin type

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cedana/cedana/pkg/utils"
)

var featureVersion = Feature[string]{"Version", "version"}

type (
	Type   int
	Status int
)

const (
	UNIMPLEMENTED Type = iota // Go plugin that is not yet implemented
	DEPRECATED                // Go plugin that is no longer maintained
	EXPERIMENTAL              // Go plugin that is not yet stable
	EXTERNAL                  // Not a Go plugin
	SUPPORTED                 // Go plugin that is supported by Cedana
)

const (
	UNKNOWN Status = iota
	AVAILABLE
	INSTALLED
	OUTDATED
)

// Represents plugin information
type Plugin struct {
	Name             string    `json:"name"`
	Type             Type      `json:"type"`
	Status           Status    `json:"status"`
	Version          string    `json:"version"`
	AvailableVersion string    `json:"latest_version"`
	Libraries        []Binary  `json:"libraries"`
	Binaries         []Binary  `json:"binaries"`
	Size             int64     `json:"size"` // in bytes
	PublishedAt      time.Time `json:"published_at"`
}

type Binary struct {
	Name          string `json:"name"`
	Checksum      string `json:"checksum"`                 // CRC32
	InstallDir    string `json:"install_path"`             // Fixed path where the binary must be installed
	OptionalGroup string `json:"optional_group,omitempty"` // All-or-none optional companion group name
}

/////////////////
//// Methods ////
/////////////////

func (t Type) String() string {
	switch t {
	case SUPPORTED:
		return "supported"
	case EXPERIMENTAL:
		return "experimental"
	case DEPRECATED:
		return "deprecated"
	case UNIMPLEMENTED:
		return "unimplemented"
	default:
		return "-"
	}
}

func (s Status) String() string {
	switch s {
	case AVAILABLE:
		return "available"
	case INSTALLED:
		return "installed"
	case OUTDATED:
		return "outdated"
	default:
		return "unknown"
	}
}

// SyncVersion fetches the version of the locally installed plugin
func (p *Plugin) SyncVersion() {
	version := "unknown"
	switch p.Type {
	case SUPPORTED: // can fetch from symbol
		featureVersion.IfAvailable(func(name string, versionSym string) error {
			version = strings.TrimSpace(versionSym)
			return nil
		}, p.Name)
	case EXTERNAL: // can fetch by executing first binary with flag
		if len(p.Binaries) < 1 {
			break
		}
		binary := p.Binaries[0]
		if !strings.HasSuffix(binary.Name, ".sh") { // dont do for scripts
			cmd := exec.Command(binary.Name, "--version")
			cmd.Env = append(os.Environ(), "PATH="+BinDir+":"+os.Getenv("PATH"))
			if out, err := cmd.Output(); err == nil {
				if v := strings.TrimSpace(string(out)); v != "" {
					version = v
				}
			}
		}
	}

	if version != "unknown" {
		// Get first line
		if i := strings.Index(version, "\n"); i > 0 {
			version = version[:i]
		}

		// Get last word
		if i := strings.LastIndex(version, " "); i > 0 {
			version = version[i+1:]
		}

		// Add 'v' prefix if missing, and version starts with a number
		if version != "" && version[0] >= '0' && version[0] <= '9' {
			version = "v" + version
		}
	}

	// If still unknown, get version from parent plugin
	if version == "unknown" && strings.Contains(p.Name, "/") {
		parentName := strings.Split(p.Name, "/")[0]
		var parent *Plugin
		for _, plugin := range Registry {
			if plugin.Name == parentName {
				parent = &plugin
				break
			}
		}
		if parent != nil {
			parent.SyncVersion()
			version = parent.Version
		}
	}

	p.Version = version
}

// A copy whose files can be changed (e.g. by SyncInstalled) without changing the
// original's: a plain copy shares their backing arrays, so syncing a copy of a Registry
// entry would write into the global Registry, which concurrent requests share.
func (p Plugin) clone() Plugin {
	p.Libraries = slices.Clone(p.Libraries)
	p.Binaries = slices.Clone(p.Binaries)
	return p
}

// Syncs plugin information with local info, whether it is installed or not.
// Also fetches the local installed version.
func (p *Plugin) SyncInstalled() {
	// Check if all required plugin files are installed; optional groups are tracked
	// all-or-none so legacy 3-file installs are valid while partial groups are detected.
	var err error
	var s os.FileInfo
	reqLibs, foundReqLibs := 0, 0
	reqBins, foundReqBins := 0, 0
	size := int64(0)

	groupTotal := map[string]int{}
	groupFound := map[string]int{}

	for i, file := range p.Libraries {
		if file.OptionalGroup != "" {
			groupTotal[file.OptionalGroup]++
		} else {
			reqLibs++
		}
		var path string
		if file.InstallDir == "" {
			path = filepath.Join(LibDir, file.Name)
		} else {
			path = filepath.Join(file.InstallDir, file.Name)
		}
		if s, err = os.Stat(path); err != nil || s.IsDir() {
			p.Libraries[i].Checksum = ""
			continue
		}
		size += s.Size()
		p.Libraries[i].Checksum, _ = utils.FileCRC32Sum(path)
		if file.OptionalGroup != "" {
			groupFound[file.OptionalGroup]++
		} else {
			foundReqLibs++
		}
	}
	if foundReqLibs < reqLibs {
		return
	}

	for i, file := range p.Binaries {
		if file.OptionalGroup != "" {
			groupTotal[file.OptionalGroup]++
		} else {
			reqBins++
		}
		var path string
		if file.InstallDir == "" {
			path = filepath.Join(BinDir, file.Name)
		} else {
			path = filepath.Join(file.InstallDir, file.Name)
		}
		if s, err = os.Stat(path); err != nil || s.IsDir() {
			p.Binaries[i].Checksum = ""
			continue
		}
		size += s.Size()
		p.Binaries[i].Checksum, _ = utils.FileCRC32Sum(path)
		if file.OptionalGroup != "" {
			groupFound[file.OptionalGroup]++
		} else {
			foundReqBins++
		}
	}
	if foundReqBins < reqBins {
		return
	}
	// If an optional group is only partially present on disk, do not report INSTALLED so
	// a subsequent install/update reconciles or removes the stale member.
	for grp, total := range groupTotal {
		if f := groupFound[grp]; f > 0 && f < total {
			p.Status = OUTDATED
			p.Size = size
			p.SyncVersion()
			return
		}
	}
	p.Status = INSTALLED
	p.Size = size
	p.SyncVersion()
}

// BinaryPaths returns the full paths of the plugin binaries
func (p *Plugin) BinaryPaths() []string {
	paths := make([]string, len(p.Binaries))
	for i, bin := range p.Binaries {
		if bin.InstallDir != "" {
			paths[i] = filepath.Join(bin.InstallDir, bin.Name)
		} else {
			paths[i] = filepath.Join(BinDir, bin.Name)
		}
	}
	return paths
}

// LibraryPaths returns the full paths of the plugin libraries
func (p *Plugin) LibraryPaths() []string {
	paths := make([]string, len(p.Libraries))
	for i, lib := range p.Libraries {
		if lib.InstallDir != "" {
			paths[i] = filepath.Join(lib.InstallDir, lib.Name)
		} else {
			paths[i] = filepath.Join(LibDir, lib.Name)
		}
	}
	return paths
}

// Checksum returns the concatenated checksum of all libraries and binaries
func (p *Plugin) Checksum() string {
	var total strings.Builder
	for _, lib := range p.Libraries {
		total.WriteString(lib.Checksum)
	}
	for _, bin := range p.Binaries {
		total.WriteString(bin.Checksum)
	}
	return total.String()
}

func (p *Plugin) IsInstalled() bool {
	if p == nil {
		return false
	}
	return p.Status == INSTALLED || p.Status == OUTDATED
}

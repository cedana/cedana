package plugins

// Defines the plugin type

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cedana/cedana/pkg/utils"
)

var (
	featureVersion = Feature[string]{"Version", "version"}
	// What the plugin's part of a dump looks like; see FormatFlag.
	featureCheckpointFormat = Feature[uint32]{"CheckpointFormat", "checkpoint format"}
)

// FormatFlag asks an external plugin's first binary for its checkpoint format: it prints one
// number, raised in that component's own repository only when it starts writing something its
// older releases cannot read.
const FormatFlag = "--checkpoint-format"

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
	Format           uint32    `json:"checkpoint_format,omitempty"` // 0 when it does not say
	AvailableVersion string    `json:"latest_version"`
	Libraries        []Binary  `json:"libraries"`
	Binaries         []Binary  `json:"binaries"`
	Size             int64     `json:"size"` // in bytes
	PublishedAt      time.Time `json:"published_at"`
}

type Binary struct {
	Name       string `json:"name"`
	Checksum   string `json:"checksum"`     // CRC32
	InstallDir string `json:"install_path"` // Fixed path where the binary must be installed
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
	// Check if all plugin files are installed
	var err error
	var s os.FileInfo
	found := 0
	size := int64(0)

	for i, file := range p.Libraries {
		var path string
		if file.InstallDir == "" {
			path = filepath.Join(LibDir, file.Name)
		} else {
			path = filepath.Join(file.InstallDir, file.Name)
		}
		if s, err = os.Stat(path); err != nil || s.IsDir() {
			continue
		}
		found += 1
		size += s.Size()
		p.Libraries[i].Checksum, _ = utils.FileCRC32Sum(path)
	}
	if found < len(p.Libraries) {
		return
	}

	found = 0
	for i, file := range p.Binaries {
		var path string
		if file.InstallDir == "" {
			path = filepath.Join(BinDir, file.Name)
		} else {
			path = filepath.Join(file.InstallDir, file.Name)
		}
		if s, err = os.Stat(path); err != nil || s.IsDir() {
			continue
		}
		found += 1
		size += s.Size()
		p.Binaries[i].Checksum, _ = utils.FileCRC32Sum(path)
	}
	if found < len(p.Binaries) {
		return
	}
	p.Status = INSTALLED
	p.Size = size
	p.SyncVersion()
	p.SyncFormat()
}

// SyncFormat fetches the checkpoint format of the locally installed plugin: a plugin library's
// CheckpointFormat symbol, or what its first binary prints for FormatFlag. 0 when it does not say.
func (p *Plugin) SyncFormat() {
	p.Format = 0
	switch p.Type {
	case SUPPORTED:
		featureCheckpointFormat.IfAvailable(func(_ string, format uint32) error {
			p.Format = format
			return nil
		}, p.Name)
	case EXTERNAL:
		if len(p.Binaries) > 0 && !strings.HasSuffix(p.Binaries[0].Name, ".sh") {
			p.Format = BinaryFormat(p.Binaries[0].Name)
		}
	}
}

// BinaryFormat runs binary (a name looked up in BinDir and the PATH, or a path) with FormatFlag;
// 0 if it fails or prints anything but one number.
func BinaryFormat(binary string) uint32 {
	cmd := exec.Command(binary, FormatFlag)
	cmd.Env = append(os.Environ(), "PATH="+BinDir+":"+os.Getenv("PATH"))
	out, err := cmd.Output()
	if err != nil {
		return 0
	}
	format, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 32)
	if err != nil {
		return 0
	}
	return uint32(format)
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

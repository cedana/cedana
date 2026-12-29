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
)

// FormatFlag asks an external plugin's first binary for its checkpoint format: it prints one
// number, raised in that component's own repository only when it starts writing something its
// older releases cannot read. Lines after it may name facts of this machine that a restore
// compares, one "name=value" each (a driver's version).
const FormatFlag = "--checkpoint-format"

// CapsFlag asks a plugin's binary which capabilities its file may have, by their numbers. Whoever runs it
// has them then, so it names them only if it is made for that: one that doesn't know the flag gets none.
const CapsFlag = "--file-capabilities"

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
	Name             string            `json:"name"`
	Type             Type              `json:"type"`
	Status           Status            `json:"status"`
	Version          string            `json:"version"`
	Format           uint32            `json:"checkpoint_format,omitempty"` // of an external plugin; 0 when it does not say
	Facts            map[string]string `json:"checkpoint_facts,omitempty"`  // of this machine, by name; see FormatFlag
	AvailableVersion string            `json:"latest_version"`
	Libraries        []Binary          `json:"libraries"`
	Binaries         []Binary          `json:"binaries"`
	Size             int64             `json:"size"` // in bytes
	PublishedAt      time.Time         `json:"published_at"`
}

type Binary struct {
	Name       string `json:"name"`
	Checksum   string `json:"checksum"`     // CRC32
	InstallDir string `json:"install_path"` // Fixed path where the binary must be installed
	Caps       bool   `json:"-"`            // It is to have capabilities (see CapsFlag)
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

// BinaryVersion is the version a binary says it is of, "unknown" when it doesn't.
func BinaryVersion(binary string) string {
	out, err := exec.Command(binary, "--version").Output()
	if err != nil {
		return "unknown"
	}
	return tidyVersion(string(out))
}

func tidyVersion(version string) string {
	version, _, _ = strings.Cut(strings.TrimSpace(version), "\n")
	version = version[strings.LastIndex(version, " ")+1:]
	if version == "" {
		return "unknown"
	}
	// Add 'v' prefix if missing, and version starts with a number
	if version[0] >= '0' && version[0] <= '9' {
		version = "v" + version
	}
	return version
}

// SyncVersion fetches the version of the locally installed plugin
func (p *Plugin) SyncVersion() {
	version := "unknown"
	switch p.Type {
	case SUPPORTED: // can fetch from symbol
		featureVersion.IfAvailable(func(name string, versionSym string) error {
			version = tidyVersion(versionSym)
			return nil
		}, p.Name)
	case EXTERNAL: // can fetch by executing first binary with flag
		if len(p.Binaries) < 1 {
			break
		}
		binary := p.Binaries[0]
		if !strings.HasSuffix(binary.Name, ".sh") { // dont do for scripts
			version = BinaryVersion(p.BinaryPaths()[0])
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

// External is whether the plugin is released on its own, rather than with cedana.
func (p *Plugin) External() bool { return p.Type == EXTERNAL }

// IsNative is whether name is one of cedana's own plugins, which are released with it.
func IsNative(name string) bool {
	return slices.ContainsFunc(Registry, func(p Plugin) bool { return p.Name == name && !p.External() })
}

// SyncFormat fetches the checkpoint format of the locally installed external plugin: what its
// first binary prints for FormatFlag, with its facts. 0 when it does not say. What cedana's own
// plugins write is in cedana's format (manifest.Format).
func (p *Plugin) SyncFormat() {
	p.Format, p.Facts = 0, nil
	if p.External() && len(p.Binaries) > 0 && !strings.HasSuffix(p.Binaries[0].Name, ".sh") {
		p.Format, p.Facts = BinaryFormat(p.BinaryPaths()[0])
	}
}

// binaryCaps runs binary with CapsFlag, and returns the capabilities it names.
func binaryCaps(binary string) (capabilities []int, err error) {
	out, err := exec.Command(binary, CapsFlag).Output()
	if err != nil {
		return nil, err
	}
	for _, field := range strings.Fields(string(out)) {
		c, err := strconv.ParseUint(field, 10, 6)
		if err != nil {
			return nil, err
		}
		capabilities = append(capabilities, int(c))
	}
	return capabilities, nil
}

// BinaryFormat runs binary (a path, or a name looked up in the PATH) with FormatFlag, and returns
// the format and facts it prints; 0 and none if it fails or its first line is not one number.
// Lines that are not "name=value" are left out.
func BinaryFormat(binary string) (uint32, map[string]string) {
	out, err := exec.Command(binary, FormatFlag).Output()
	if err != nil {
		return 0, nil
	}
	first, rest, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	format, err := strconv.ParseUint(strings.TrimSpace(first), 10, 32)
	if err != nil {
		return 0, nil
	}
	var facts map[string]string
	for line := range strings.Lines(rest) {
		name, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || name == "" || value == "" {
			continue
		}
		if facts == nil {
			facts = map[string]string{}
		}
		facts[name] = value
	}
	return uint32(format), facts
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

package manifest

import (
	"cmp"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/version"
)

// A dump is made of parts, each written by a component released on its own, and a restore compares
// every part with the same component on its own machine:
const (
	PartCedana = "cedana" // the dump itself, and the machine it was taken on
	PartCRIU   = "criu"   // the process images
	// and what each plugin released on its own wrote, by the plugin's name
)

// Facts of a part, by name.
const (
	FactArch        = "cpu.arch"             // cedana
	FactKernel      = "kernel.release"       // cedana
	FactPlugins     = "plugins"              // cedana: its own plugins, which are released with it, that the dump needs or the machine has
	FactNotEntitled = "plugins.not-entitled" // cedana, of a machine: those its install left out, as its organization is not entitled to them
	FactChecksum    = "checksum"             // of the state a plugin dumped, checked after a restore
	FactParent      = "parent"               // of a plugin's part: the dump it was made on top of
	FactBuild       = "build"                // of a plugin whose files workloads hold: the build the dumped one runs with, or those the machine has
)

// Format is what cedana's own part of a dump looks like: the dump's layout, what cedana's own
// plugins put in it, and its manifest. Every other component declares its own format in its own
// repository (see plugins.FormatFlag), so raising one never needs a change here. Raise a format only when the component starts writing
// something its older releases cannot read, never just because it was released.
const Format = 1

// Behind is how many formats back a component still reads: a node restores a part whose format is
// its own or up to Behind before it, so every component reads its last Behind+1 formats.
const Behind = 4

// Machine returns the components on this machine: what a dump taken here can be made of, and what a
// dump is compared with to restore here. Those released on their own that write no part of a dump
// are there for their version.
func Machine(installed []plugins.Plugin) map[string]*daemon.Part {
	part := func(name, release string, format uint32, facts map[string]string) *daemon.Part {
		p := &daemon.Part{Format: format, Version: release}
		addFacts(p, facts)
		return p
	}
	parts := map[string]*daemon.Part{
		PartCedana: part(PartCedana, version.GetVersion(), Format, map[string]string{FactArch: runtime.GOARCH, FactKernel: kernel()}),
	}
	var own []string
	for _, p := range installed {
		switch {
		case !p.IsInstalled():
		case !p.External():
			own = append(own, p.Name)
		default:
			parts[p.Name] = part(p.Name, p.Version, p.Format, p.Facts)
			if p.Held {
				setBuilds(parts[p.Name], p.Builds())
			}
		}
	}
	slices.Sort(own)
	setPlugins(parts[PartCedana], own)
	// CRIU runs from the configured path, else the plugin's, else the PATH (see criu.New).
	if parts[PartCRIU] == nil || config.Global.CRIU.BinaryPath != "" {
		delete(parts, PartCRIU)
		binary := cmp.Or(config.Global.CRIU.BinaryPath, "criu")
		if _, err := exec.LookPath(binary); err == nil {
			format, facts := plugins.BinaryFormat(binary)
			parts[PartCRIU] = part(PartCRIU, "", format, facts)
		}
	}
	return parts
}

// written returns the parts of a dump just taken on this machine: of everything installed, only
// what wrote or stored it. by are the plugins released on their own that did (see New).
func written(req *daemon.DumpReq, path string, by map[string]map[string]string, installed []plugins.Plugin) map[string]*daemon.Part {
	var needs []string
	if t := req.GetType(); t != "" && t != "process" {
		needs = append(needs, t)
	}
	if scheme, _, remote := strings.Cut(path, "://"); remote {
		needs = append(needs, "storage/"+scheme)
	}
	machine := Machine(installed)
	parts := map[string]*daemon.Part{PartCedana: machine[PartCedana]}
	setPlugins(parts[PartCedana], needs)
	if criu := machine[PartCRIU]; criu != nil {
		parts[PartCRIU] = criu
	}
	for name, facts := range by {
		if p := machine[name]; p != nil {
			if build := plugins.Kept(name, facts[FactBuild]); build != nil { // not always the installed one
				p.Version, p.Format = build.Version, build.Format
			}
			delete(p.Facts, FactBuild)
			addFacts(p, facts)
			parts[name] = p
		}
	}
	return parts
}

// addFacts adds the facts that have a value to the part.
func addFacts(p *daemon.Part, facts map[string]string) {
	for fact, value := range facts {
		if value == "" {
			continue
		}
		if p.Facts == nil {
			p.Facts = map[string]*daemon.Fact{}
		}
		p.Facts[fact] = &daemon.Fact{Values: []string{value}}
	}
}

func setBuilds(p *daemon.Part, builds []string) {
	if p.Facts == nil {
		p.Facts = map[string]*daemon.Fact{}
	}
	p.Facts[FactBuild] = &daemon.Fact{Values: builds}
}

func setPlugins(cedana *daemon.Part, names []string) {
	if len(names) == 0 {
		delete(cedana.Facts, FactPlugins)
		return
	}
	cedana.Facts[FactPlugins] = &daemon.Fact{Values: names}
}

// Checksum is the checksum of the state that a plugin dumped, if one gave it.
func Checksum(m *daemon.Manifest) string {
	for _, part := range m.GetParts() {
		if values := part.GetFacts()[FactChecksum].GetValues(); len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

// A Rule says how a fact of a dump's part must relate to the same fact of that component on the
// machine restoring it. It applies only when both report the fact. Most rules warn: a restore is
// refused only for what is known not to work, and rules are tightened as that becomes known.
type Rule struct {
	Part, Fact string
	Holds      func(dump, machine []string) bool
	Block      bool
	Why        string
}

var rules = []Rule{
	{PartCedana, FactArch, same, true, "a dump restores only on the CPU architecture it was taken on"},
	{PartCedana, FactKernel, NotNewer, false, "the dump was taken on a newer kernel"},
}

// Check compares a dump with the components of this machine, by the rules here and those of the
// plugins. A restore must not go ahead with any block; warnings say what may go wrong without
// refusing it.
func Check(m *daemon.Manifest, machine map[string]*daemon.Part, plugin []Rule) (blocks, warnings []string) {
	names := make([]string, 0, len(m.GetParts()))
	for name := range m.GetParts() {
		names = append(names, name)
	}
	slices.Sort(names)
	needs := slices.Clone(m.GetParts()[PartCedana].GetFacts()[FactPlugins].GetValues())
	for _, name := range names {
		dump, here := m.GetParts()[name], machine[name]
		if plugins.IsNative(name) { // a part of its own in dumps of the builds before this one
			needs = append(needs, name)
			continue
		}
		if here == nil {
			blocks = append(blocks, fmt.Sprintf("%s: the dump has a part written by it, and it is not installed on this machine", name))
			continue
		}
		// A part that names its plugin's build is restored with that build, whichever is installed
		if dump.GetFacts()[FactBuild] == nil {
			switch {
			case dump.GetFormat() == 0 || here.GetFormat() == 0: // one side does not say
			case dump.GetFormat() > here.GetFormat():
				blocks = append(blocks, fmt.Sprintf("%s: the dump's part is in format %d, newer than this machine's %d", name, dump.GetFormat(), here.GetFormat()))
			case dump.GetFormat()+Behind < here.GetFormat():
				blocks = append(blocks, fmt.Sprintf("%s: the dump's part is in format %d, more than %d behind this machine's %d", name, dump.GetFormat(), Behind, here.GetFormat()))
			}
			if older(here.GetVersion(), dump.GetVersion()) {
				warnings = append(warnings, fmt.Sprintf("%s: the dump was written by a newer release (%s) than is installed here (%s)", name, dump.GetVersion(), here.GetVersion()))
			}
		}
		for _, r := range slices.Concat(rules, plugin) {
			if r.Part != name {
				continue
			}
			was, is := dump.GetFacts()[r.Fact].GetValues(), here.GetFacts()[r.Fact].GetValues()
			if len(was) == 0 || len(is) == 0 || r.Holds(was, is) {
				continue
			}
			reason := fmt.Sprintf("%s %s: %s (dump %s, this machine %s)", name, r.Fact, r.Why, strings.Join(was, ", "), strings.Join(is, ", "))
			if r.Block {
				blocks = append(blocks, reason)
			} else {
				warnings = append(warnings, reason)
			}
		}
	}
	for _, name := range needs {
		if !slices.Contains(machine[PartCedana].GetFacts()[FactPlugins].GetValues(), name) {
			blocks = append(blocks, fmt.Sprintf("cedana: the dump needs its %s plugin, which is not installed on this machine", name))
		}
	}
	return blocks, warnings
}

func same(dump, machine []string) bool { return slices.Equal(dump, machine) }

// NotNewer holds unless the dump's version is known to be after the machine's.
func NotNewer(dump, machine []string) bool { return !older(machine[0], dump[0]) }

// Has holds if the dump's value is one of the machine's.
func Has(dump, machine []string) bool { return slices.Contains(machine, dump[0]) }

// SameMajor holds unless the two versions are known to differ in their first number.
func SameMajor(dump, machine []string) bool {
	x, y := numbers.FindStringSubmatch(dump[0]), numbers.FindStringSubmatch(machine[0])
	return x == nil || y == nil || x[1] == y[1]
}

var numbers = regexp.MustCompile(`^v?(\d+)(?:\.(\d+))?(?:\.(\d+))?`)

// older reports whether version a is before version b, by their leading numbers. Versions that
// do not start with numbers (a build off a branch) are never older.
func older(a, b string) bool {
	x, y := numbers.FindStringSubmatch(a), numbers.FindStringSubmatch(b)
	if x == nil || y == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			return m < n
		}
	}
	return false
}

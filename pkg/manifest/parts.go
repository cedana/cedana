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
	PartCedana   = "cedana"   // the dump itself, and the machine it was taken on
	PartCRIU     = "criu"     // the process images
	PartGPU      = "gpu"      // GPU state, when the processes used one
	PartStreamer = "streamer" // the files of a streamed dump
)

// Facts of a part, by name.
const (
	FactArch        = "cpu.arch"             // cedana
	FactKernel      = "kernel.release"       // cedana
	FactPlugins     = "plugins"              // cedana: its own plugins, which are released with it, that the dump needs or the machine has
	FactNotEntitled = "plugins.not-entitled" // cedana, of a machine: those its install left out, as its organization is not entitled to them
	FactGPUDriver   = "driver.version"       // gpu
	FactCUDA        = "cuda.version"         // gpu: the CUDA version the driver supports
	FactGPUChecksum = "checksum"             // gpu: of the state, checked after a restore
	FactGPUParent   = "parent"               // gpu: the dump a delta was taken against
)

// Format is what cedana's own part of a dump looks like: the dump's layout, what cedana's plugins
// (runc, containerd, storage/s3...) put in it, and its manifest. Every other component declares its own format in its own repository (see plugins.FormatFlag), so
// raising one never needs a change here. Raise a format only when the component starts writing
// something its older releases cannot read, never just because it was released.
const Format = 1

// Behind is how many formats back a component still reads: a node restores a part whose format is
// its own or up to Behind before it, so every component reads its last Behind+1 formats.
const Behind = 4

// Machine returns the components on this machine: what a dump taken here can be made of, and what a
// dump is compared with to restore here. Those released on their own that write no part of a dump
// (oci-runtime, csx) are there for their version.
func Machine(installed []plugins.Plugin) map[string]*daemon.Part {
	part := func(name, release string, format uint32, facts map[string]string) *daemon.Part {
		p := &daemon.Part{Format: format, Version: release}
		for fact, value := range facts {
			if value != "" {
				if p.Facts == nil {
					p.Facts = map[string]*daemon.Fact{}
				}
				p.Facts[fact] = &daemon.Fact{Values: []string{value}}
			}
		}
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
		}
	}
	slices.Sort(own)
	setPlugins(parts[PartCedana], own)
	// CRIU also runs from a configured path or the PATH, with no plugin installed.
	if parts[PartCRIU] == nil {
		binary := cmp.Or(config.Global.CRIU.BinaryPath, "criu")
		if _, err := exec.LookPath(binary); err == nil {
			format, facts := plugins.BinaryFormat(binary)
			parts[PartCRIU] = part(PartCRIU, "", format, facts)
		}
	}
	return parts
}

// written returns the parts of a dump just taken on this machine: of everything installed, only
// what wrote or stored it.
func written(req *daemon.DumpReq, resp *daemon.DumpResp, path string, installed []plugins.Plugin) map[string]*daemon.Part {
	took := []string{PartCedana, PartCRIU}
	if resp.GetState().GetGPUEnabled() {
		took = append(took, PartGPU)
	}
	if req.GetLabels()[LabelStreams] != "" {
		took = append(took, PartStreamer)
	}
	var needs []string
	if t := req.GetType(); t != "" && t != "process" {
		needs = append(needs, t)
	}
	if scheme, _, remote := strings.Cut(path, "://"); remote {
		needs = append(needs, "storage/"+scheme)
	}
	machine, parts := Machine(installed), map[string]*daemon.Part{}
	setPlugins(machine[PartCedana], needs)
	for _, name := range took {
		if p := machine[name]; p != nil {
			parts[name] = p
		}
	}
	if gpu := parts[PartGPU]; gpu != nil {
		for fact, value := range map[string]string{FactGPUChecksum: resp.GetChecksum(), FactGPUParent: resp.GetGPUParent()} {
			if value != "" {
				if gpu.Facts == nil {
					gpu.Facts = map[string]*daemon.Fact{}
				}
				gpu.Facts[fact] = &daemon.Fact{Values: []string{value}}
			}
		}
	}
	return parts
}

func setPlugins(cedana *daemon.Part, names []string) {
	if len(names) == 0 {
		delete(cedana.Facts, FactPlugins)
		return
	}
	cedana.Facts[FactPlugins] = &daemon.Fact{Values: names}
}

// GPUChecksum is the checksum of the dump's GPU state, if it has one.
func GPUChecksum(m *daemon.Manifest) string {
	return strings.Join(m.GetParts()[PartGPU].GetFacts()[FactGPUChecksum].GetValues(), "")
}

// A rule says how a fact of a dump's part must relate to the same fact of that component on the
// machine restoring it. It applies only when both report the fact. Most rules warn: a restore is
// refused only for what is known not to work, and rules are tightened as that becomes known.
type rule struct {
	part, fact string
	holds      func(dump, machine []string) bool
	block      bool
	why        string
}

var rules = []rule{
	{PartCedana, FactArch, same, true, "a dump restores only on the CPU architecture it was taken on"},
	{PartCedana, FactKernel, notNewer, false, "the dump was taken on a newer kernel"},
	{PartGPU, FactGPUDriver, sameMajor, false, "the GPU driver differs from the one the dump was taken with"},
	{PartGPU, FactCUDA, notNewer, false, "the dump was taken under a newer CUDA than this machine's driver supports, which its processes' CUDA runtime may need"},
}

// Check compares a dump with the components of this machine. A restore must not go ahead with any
// block; warnings say what may go wrong without refusing it.
func Check(m *daemon.Manifest, machine map[string]*daemon.Part) (blocks, warnings []string) {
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
		for _, r := range rules {
			if r.part != name {
				continue
			}
			was, is := dump.GetFacts()[r.fact].GetValues(), here.GetFacts()[r.fact].GetValues()
			if len(was) == 0 || len(is) == 0 || r.holds(was, is) {
				continue
			}
			reason := fmt.Sprintf("%s %s: %s (dump %s, this machine %s)", name, r.fact, r.why, strings.Join(was, ", "), strings.Join(is, ", "))
			if r.block {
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

// notNewer holds unless the dump's version is known to be after the machine's.
func notNewer(dump, machine []string) bool { return !older(machine[0], dump[0]) }

// sameMajor holds unless the two versions are known to differ in their first number.
func sameMajor(dump, machine []string) bool {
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

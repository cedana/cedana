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

// A dump is made of parts, each written by one component, and a restore compares every part with
// the same component on its own machine. The parts every dump has, and the GPU's:
const (
	PartCedana = "cedana" // the dump itself, and the machine it was taken on
	PartCRIU   = "criu"   // the process images
	PartGPU    = "gpu"    // GPU state, when the processes used one
)

// Facts of a part, by name.
const (
	FactArch        = "cpu.arch"       // cedana
	FactKernel      = "kernel.release" // cedana
	FactGPUDriver   = "driver.version" // gpu
	FactCUDA        = "cuda.versions"  // gpu: every CUDA runtime the processes had loaded, or a machine offers
	FactGPUChecksum = "checksum"       // gpu: of the state, checked after a restore
	FactGPUParent   = "parent"         // gpu: the dump a delta was taken against
)

// Format is what cedana's own part of a dump looks like: the dump's layout and its manifest. Every
// other component declares its own format in its own repository (see plugins.FormatFlag), so
// raising one never needs a change here. Raise a format only when the component starts writing
// something its older releases cannot read, never just because it was released.
const Format = 1

// Behind is how many formats back a component still reads: a node restores a part whose format is
// its own or up to Behind before it, so every component reads its last Behind+1 formats.
const Behind = 4

// Machine returns the components on this machine: what a dump taken here is made of, and what a
// dump is compared with to restore here.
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
	for _, p := range installed {
		if !p.IsInstalled() {
			continue
		}
		var facts map[string]string
		if p.Name == PartGPU {
			facts = map[string]string{FactGPUDriver: gpuDriver()}
		}
		parts[p.Name] = part(p.Name, p.Version, p.Format, facts)
	}
	// CRIU also runs from a configured path or the PATH, with no plugin installed.
	if parts[PartCRIU] == nil {
		binary := cmp.Or(config.Global.CRIU.BinaryPath, "criu")
		if _, err := exec.LookPath(binary); err == nil {
			parts[PartCRIU] = part(PartCRIU, "", plugins.BinaryFormat(binary), nil)
		}
	}
	return parts
}

// written returns the parts of a dump just taken on this machine: of everything installed, only
// what wrote or stored it.
func written(req *daemon.DumpReq, resp *daemon.DumpResp, path string, installed []plugins.Plugin) map[string]*daemon.Part {
	took := []string{PartCedana, PartCRIU, req.GetType()}
	if scheme, _, remote := strings.Cut(path, "://"); remote {
		took = append(took, "storage/"+scheme)
	}
	if resp.GetState().GetGPUEnabled() {
		took = append(took, PartGPU)
	}
	machine, parts := Machine(installed), map[string]*daemon.Part{}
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
	{PartGPU, FactCUDA, subset, false, "the dump used a CUDA version this machine does not have"},
}

// Check compares a dump with the components of this machine. A restore must not go ahead with any
// block; warnings say what may go wrong without refusing it.
func Check(m *daemon.Manifest, machine map[string]*daemon.Part) (blocks, warnings []string) {
	names := make([]string, 0, len(m.GetParts()))
	for name := range m.GetParts() {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		dump, here := m.GetParts()[name], machine[name]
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
	return blocks, warnings
}

func same(dump, machine []string) bool { return slices.Equal(dump, machine) }

// subset holds when the machine has every value the dump has.
func subset(dump, machine []string) bool {
	return !slices.ContainsFunc(dump, func(v string) bool { return !slices.Contains(machine, v) })
}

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

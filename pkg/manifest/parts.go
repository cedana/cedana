package manifest

import (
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

// A component's format says what its part of a dump looks like. It is raised only when the
// component starts writing something its older releases cannot read, and oldest follows only when
// it stops reading an old one: never just because there was a release.
type format struct{ current, oldest uint32 }

var formats = map[string]format{
	PartCedana: {1, 1},
	PartCRIU:   {1, 1},
	PartGPU:    {1, 1},
}

// Machine returns the components on this machine: what a dump taken here is made of, and what a
// dump is compared with to restore here.
func Machine(installed []plugins.Plugin) map[string]*daemon.Part {
	part := func(name, release string, facts map[string]string) *daemon.Part {
		f, known := formats[name]
		if !known {
			f = format{1, 1}
		}
		p := &daemon.Part{Format: f.current, OldestFormat: f.oldest, Version: release}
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
		PartCedana: part(PartCedana, version.GetVersion(), map[string]string{FactArch: runtime.GOARCH, FactKernel: kernel()}),
	}
	for _, p := range installed {
		if !p.IsInstalled() {
			continue
		}
		var facts map[string]string
		if p.Name == PartGPU {
			facts = map[string]string{FactGPUDriver: gpuDriver()}
		}
		parts[p.Name] = part(p.Name, p.Version, facts)
	}
	// CRIU also runs from a configured path or the PATH, with no plugin installed.
	if parts[PartCRIU] == nil {
		if _, err := exec.LookPath("criu"); config.Global.CRIU.BinaryPath != "" || err == nil {
			parts[PartCRIU] = part(PartCRIU, "", nil)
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
			p.OldestFormat = 0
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
	if v := m.GetVersion(); v < OldestVersion || v > Version {
		blocks = append(blocks, fmt.Sprintf(
			"manifest version %d is outside the versions this release reads (%d to %d)", v, OldestVersion, Version,
		))
	}
	// Dumps are restorable for a fixed number of releases, whatever their formats.
	if writer := m.GetParts()[PartCedana].GetVersion(); older(writer, version.OldestRestorable) {
		blocks = append(blocks, fmt.Sprintf(
			"taken by cedana %s, older than %s, the oldest release %s restores from", writer, version.OldestRestorable, version.GetVersion(),
		))
	}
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
			blocks = append(blocks, fmt.Sprintf("%s: the dump's part is in format %d, and %s here reads up to %d", name, dump.GetFormat(), here.GetVersion(), here.GetFormat()))
		case dump.GetFormat() < here.GetOldestFormat():
			blocks = append(blocks, fmt.Sprintf("%s: the dump's part is in format %d, and %s here no longer reads below %d", name, dump.GetFormat(), here.GetVersion(), here.GetOldestFormat()))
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

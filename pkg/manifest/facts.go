package manifest

import (
	"fmt"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/version"
)

// Facts are what a dump is compared by with the machine that restores it. Each is a name and its
// values; whoever knows a thing reports it under its own name, and a fact only one side reports
// is not compared.
const (
	FactCedana    = "cedana.version"
	FactArch      = "cpu.arch"
	FactKernel    = "kernel.release"
	FactGPUDriver = "gpu.driver.version"
	// Every CUDA runtime a dumped process had loaded, or a machine offers. Reported by the GPU plugin.
	FactCUDA = "gpu.cuda.versions"
)

// FactPlugin is the name of the fact for an installed plugin's version.
func FactPlugin(name string) string { return "plugin." + name + ".version" }

// Facts returns what is known of this machine: what a dump written here records, and what a dump
// is compared with to restore here.
func Facts(installed []plugins.Plugin) map[string]*daemon.Fact {
	facts := map[string]*daemon.Fact{}
	set := func(name string, values ...string) {
		if values = slices.DeleteFunc(values, func(v string) bool { return v == "" }); len(values) > 0 {
			facts[name] = &daemon.Fact{Values: values}
		}
	}
	set(FactCedana, version.GetVersion())
	set(FactArch, runtime.GOARCH)
	set(FactKernel, kernel())
	set(FactGPUDriver, gpuDriver())
	for _, p := range installed {
		if p.IsInstalled() {
			set(FactPlugin(p.Name), p.Version)
		}
	}
	return facts
}

// A rule says how a fact of a dump must relate to the same fact of the machine restoring it. It
// applies only when both report the fact. Most rules warn: a restore is refused only for what is
// known not to work, and rules are tightened as that becomes known.
type rule struct {
	fact  string // a name, or a pattern of path.Match
	holds func(dump, machine []string) bool
	block bool
	why   string
}

var rules = []rule{
	{FactArch, same, true, "a dump restores only on the CPU architecture it was written on"},
	{FactCedana, notNewer, false, "the dump was written by a newer cedana than this one"},
	{"plugin.*.version", notNewer, false, "the dump was written with a newer plugin than is installed here"},
	{FactKernel, notNewer, false, "the dump was written on a newer kernel"},
	{FactGPUDriver, sameMajor, false, "the GPU driver differs from the one the dump was written with"},
	{FactCUDA, subset, false, "the dump used a CUDA version this machine does not have"},
}

// Check compares a dump with this machine. A restore must not go ahead with any block; warnings
// say what may go wrong without refusing it.
func Check(m *daemon.Manifest, machine map[string]*daemon.Fact) (blocks, warnings []string) {
	if v := m.GetVersion(); v < OldestVersion || v > Version {
		blocks = append(blocks, fmt.Sprintf(
			"manifest version %d is outside the versions this release restores (%d to %d)", v, OldestVersion, Version,
		))
	}
	// Dumps are restorable for a fixed number of releases, whatever else is known of them.
	if writer := strings.Join(m.GetFacts()[FactCedana].GetValues(), ""); older(writer, version.OldestRestorable) {
		blocks = append(blocks, fmt.Sprintf(
			"written by cedana %s, older than %s, the oldest release %s restores from", writer, version.OldestRestorable, version.GetVersion(),
		))
	}
	names := make([]string, 0, len(m.GetFacts()))
	for name := range m.GetFacts() {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		dump, here := m.GetFacts()[name].GetValues(), machine[name].GetValues()
		if len(dump) == 0 || len(here) == 0 {
			continue
		}
		for _, r := range rules {
			if ok, _ := path.Match(r.fact, name); !ok || r.holds(dump, here) {
				continue
			}
			reason := fmt.Sprintf("%s: %s (dump %s, this machine %s)", name, r.why, strings.Join(dump, ", "), strings.Join(here, ", "))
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

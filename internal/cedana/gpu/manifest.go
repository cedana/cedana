package gpu

import "github.com/cedana/cedana/pkg/manifest"

// PartRules are how the machine of a GPU dump must relate to the one restoring it, by the facts
// that the GPU plugin reports of its machine
var PartRules = []manifest.Rule{
	{Part: "gpu", Fact: "driver.version", Holds: manifest.SameMajor, Why: "the GPU driver differs from the one the dump was taken with"},
	{Part: "gpu", Fact: manifest.FactBuild, Holds: manifest.Has, Why: "the workload runs with a build of the GPU plugin that this machine doesn't have: a restore downloads it, and fails if it can't"},
	// The CUDA version that the driver supports
	{Part: "gpu", Fact: "cuda.version", Holds: manifest.NotNewer, Why: "the dump was taken under a newer CUDA than this machine's driver supports, which its processes' CUDA runtime may need"},
}

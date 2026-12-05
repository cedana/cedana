package keys

// Defines common keys used in this plugin

type contextKey struct{}

var CGROUP_MANAGER_CONTEXT_KEY = contextKey{}

type scratchContextKey struct{}

// The job's scratch directories (filesystem.ScratchSettings), from --scratch-dir and
// --scratch-max-size
var SCRATCH_CONTEXT_KEY = scratchContextKey{}

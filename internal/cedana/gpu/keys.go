package gpu

// Context keys through which the GPU adapters and those of the container runtimes' plugins,
// which add GPU support to a container, tell each other what they know.

type contextKey int

const (
	// string: ID of the operation's GPU controller
	ID_CONTEXT_KEY contextKey = iota

	// string: directory for the logs of the GPU controller and interception
	LOG_DIR_CONTEXT_KEY

	// Build: the build of the GPU plugin that the operation's workload runs with
	BUILD_CONTEXT_KEY

	// []int: device minors of the GPUs a restore moves the process onto, set by a plugin that
	// restores onto other GPUs than the checkpoint's (see the runc plugin's GPU remap). Passed
	// to the GPU controller, whose restore workers may start before the restored /dev has them.
	RESTORE_DEVICE_MINORS_CONTEXT_KEY

	// *[]int: device minors of the GPUs a run's container is allocated. Set to an empty slice by
	// the GPU attach adapter and filled by a plugin that knows the allocation (see the runc
	// plugin's GPU interception). Sent to the GPU controller on attach, which confines the
	// container's GPU workers to them.
	RUN_DEVICE_MINORS_CONTEXT_KEY

	// *string: receives the GPU state checksum of a successful GPU dump or restore. Set by the
	// GPU dump/restore adapters, which read it once the CRIU dump/restore returns.
	checksumKey

	// string: GPU state checksum recorded at dump (RestoreReq.Checksum); a strict restore
	// that read a different one fails before the process resumes.
	expectedChecksumKey

	// *hasher: the operation's part in signing (see HashFiles)
	hasherKey
)

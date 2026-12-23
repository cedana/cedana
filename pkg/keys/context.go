package keys

// Defines common keys used in context. Should
// be consulted when adding new keys in a plugin to avoid conflicts.

// NOTE: Do not add plugin keys here. Plugin keys should be
// defined in the plugin's own types package.

const (
	DUMP_REQ_CONTEXT_KEY = iota
	RESTORE_REQ_CONTEXT_KEY
	RUN_REQ_CONTEXT_KEY
	QUERY_REQ_CONTEXT_KEY
	QUERY_OUTPUT_CONTEXT_KEY
	QUERY_RESP_CONTEXT_KEY
	FREEZE_REQ_CONTEXT_KEY
	UNFREEZE_REQ_CONTEXT_KEY

	GPU_ID_CONTEXT_KEY
	GPU_LOG_DIR_CONTEXT_KEY
	EXIT_CODE_CHANNEL_CONTEXT_KEY

	CLIENT_CONTEXT_KEY
	PLUGIN_MANAGER_CONTEXT_KEY
	PROFILING_CONTEXT_KEY

	// []int: device minors of the GPUs a restore moves the process onto, set by a plugin that
	// restores onto other GPUs than the checkpoint's (see the runc plugin's GPU remap). Passed
	// to the GPU controller, whose restore workers may start before the restored /dev has them.
	GPU_RESTORE_DEVICE_MINORS_CONTEXT_KEY

	// *string: receives the GPU state checksum of a successful GPU dump or restore. Set by the
	// GPU dump/restore adapters, which read it once the CRIU dump/restore returns.
	GPU_CHECKSUM_CONTEXT_KEY

	// string: GPU state checksum recorded at dump (RestoreReq.Checksum); a strict restore
	// that read a different one fails before the process resumes.
	GPU_EXPECTED_CHECKSUM_CONTEXT_KEY

	// *gpu.DumpChecksum: lets an adapter wait, in a CRIU post-dump hook, for the checksum and
	// the parent checkpoint of the GPU dump running beside the CRIU dump.
	GPU_DUMP_CHECKSUM_CONTEXT_KEY

	// string: what the GPU plugin must report having checked of a signed checkpoint's files
	// (manifest.Manifest.GPUFiles) for its restore to stand.
	GPU_EXPECTED_FILES_CONTEXT_KEY

	// *[]int: device minors of the GPUs a run's container is allocated. Set to an empty slice by
	// the GPU attach adapter and filled by a plugin that knows the allocation (see the runc
	// plugin's GPU interception). Sent to the GPU controller on attach, which confines the
	// container's GPU workers to them.
	GPU_RUN_DEVICE_MINORS_CONTEXT_KEY

	// bool: the process runs below the process that has the GPU controller attached (such as a
	// payload in a container that a GPU-attached batch shell started). Set by the plugin that
	// knows it (see the slurm plugin's Apptainer dump), so that the GPU dump, freeze and
	// unfreeze adapters use the controller of the nearest ancestor. Without it the lookup is exact.
	GPU_ATTACHED_ANCESTOR_CONTEXT_KEY
)

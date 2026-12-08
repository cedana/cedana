package keys

// Defines common keys used in this plugin

type cgroupManagerKey struct{}
type mntNsHandledKey struct{}
type apptainerNsHandledKey struct{}

var (
	CGROUP_MANAGER_CONTEXT_KEY = cgroupManagerKey{}
	// MNTNS_HANDLED_CONTEXT_KEY is set to true when cedana-nsenter enters the
	// container's mount namespace directly for CRIU dump/restore.
	MNTNS_HANDLED_CONTEXT_KEY = mntNsHandledKey{}
	// APPTAINER_NS_HANDLED_CONTEXT_KEY holds map[configs.NamespaceType]bool of
	// container namespaces entered by cedana-nsenter (so SLURM's external namespace
	// recognizer skips namespaces created at or below Apptainer's starter).
	APPTAINER_NS_HANDLED_CONTEXT_KEY = apptainerNsHandledKey{}
)

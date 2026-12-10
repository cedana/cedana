package keys

// Defines common keys used in this plugin

type cgroupManagerKey struct{}
type apptainerNsHandledKey struct{}

var (
	CGROUP_MANAGER_CONTEXT_KEY = cgroupManagerKey{}
	// APPTAINER_NS_HANDLED_CONTEXT_KEY holds map[configs.NamespaceType]bool of
	// container namespaces entered by cedana-nsenter (so SLURM's external namespace
	// recognizer skips namespaces created at or below Apptainer's starter). The mount
	// namespace is always in the map: cedana-nsenter enters it for each Apptainer job.
	APPTAINER_NS_HANDLED_CONTEXT_KEY = apptainerNsHandledKey{}
)

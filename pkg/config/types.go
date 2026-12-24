package config

// XXX: Config file should have a version field to manage future changes to schema

type (
	// Cedana configuration. Each of the below fields can also be set
	// through an environment variable with the same name, prefixed, and in uppercase. E.g.
	// `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. The `env_aliases` tag below specifies
	// alternative (alias) environment variable names (comma-separated).
	Config struct {
		// Address to use for incoming/outgoing connections
		Address string `json:"address" key:"address" yaml:"address" mapstructure:"address"`
		// Protocol to use for incoming/outgoing connections (TCP, UNIX, VSOCK)
		Protocol string `json:"protocol" key:"protocol" yaml:"protocol" mapstructure:"protocol"`
		// LogLevel is the default log level used by the server
		LogLevel string `json:"log_level" key:"log_level" yaml:"log_level" mapstructure:"log_level"`
		// LogLevelNoServer is the log level for --no-server run/restore, kept separate so logs don't clutter the process output
		LogLevelNoServer string `json:"log_level_no_server" key:"log_level_no_server" yaml:"log_level_no_server" mapstructure:"log_level_no_server"`
		// Metrics is whether to send the logs and traces of every checkpoint and restore to the spoke, which keeps them in the cluster
		Metrics bool `json:"metrics" key:"metrics" yaml:"metrics" mapstructure:"metrics" env_aliases:"CEDANA_METRICS_ENABLED"`

		// Door is the Unix socket where the node's helper serves the cluster's spoke (plugins, Cedana Storage, logs and traces), which only root can open
		Door string `json:"door" key:"door" yaml:"door" mapstructure:"door"`

		// AccessKey is this machine's login to Cedana, which `cedana login` puts here on a machine that is in no cluster. The file is then root's alone
		AccessKey string `json:"access_key" key:"access_key" yaml:"access_key" mapstructure:"access_key"`
		// CloudURL is where Cedana Cloud is
		CloudURL string `json:"cloud_url" key:"cloud_url" yaml:"cloud_url" mapstructure:"cloud_url"`

		// Checkpoint and storage settings
		Checkpoint Checkpoint `json:"checkpoint" key:"checkpoint" yaml:"checkpoint" mapstructure:"checkpoint"`
		// Database details
		DB DB `json:"db" key:"db" yaml:"db" mapstructure:"db"`
		// Profiling settings
		Profiling Profiling `json:"profiling" key:"profiling" yaml:"profiling" mapstructure:"profiling"`
		// Client settings
		Client Client `json:"client" key:"client" yaml:"client" mapstructure:"client"`
		// CRIU settings and defaults
		CRIU CRIU `json:"criu" key:"criu" yaml:"criu" mapstructure:"criu"`
		// GPU is settings for the GPU plugin
		GPU GPU `json:"gpu" key:"gpu" yaml:"gpu" mapstructure:"gpu"`
		// Plugin settings
		Plugins Plugins `json:"plugins" key:"plugins" yaml:"plugins" mapstructure:"plugins"`
		// SLURM settings
		Slurm Slurm `json:"slurm" key:"slurm" yaml:"slurm" mapstructure:"slurm"`
		// K8s settings
		K8s K8s `json:"k8s" key:"k8s" yaml:"k8s" mapstructure:"k8s"`

		// AWS settings
		AWS AWS `json:"aws" key:"aws" yaml:"aws" mapstructure:"aws"`
		// CSX (Cedana Storage Express) settings
		CSX CSX `json:"csx" key:"csx" yaml:"csx" mapstructure:"csx"`
	}

	Slurm struct {
		// Unprivileged runs each job's monitor as the job's user, dumping with CAP_SYS_PTRACE and
		// CAP_CHECKPOINT_RESTORE (which cedana-slurm-task holds as file-inheritable capabilities).
		// When false, the monitor stays root and the checkpoint is given to the job's user, so the
		// storage must let root write and change ownership. cedana-slurm setup writes it on the SPANK
		// plugin's plugstack.conf line. Can also be set with CEDANA_SLURM_UNPRIVILEGED=1.
		Unprivileged bool `json:"unprivileged" key:"unprivileged" yaml:"unprivileged" mapstructure:"unprivileged"`
		// Spoke is the gRPC address (host:port) of the cluster's spoke, which runs on one compute node.
		// The helper connects to it for checkpoint requests
		Spoke string `json:"spoke" key:"spoke" yaml:"spoke" mapstructure:"spoke"`
		// SpokeCA is the path of the CA certificate that signed the spoke's. The helper fetches it
		// from the spoke, and trusts it once MUNGE says the spoke's root vouched for it
		SpokeCA string `json:"spoke_ca" key:"spoke_ca" yaml:"spoke_ca" mapstructure:"spoke_ca"`
		// SpokeAPIPort is the port of the spoke's API (HTTPS, same host as Spoke), which serves its CA
		SpokeAPIPort string `json:"spoke_api_port" key:"spoke_api_port" yaml:"spoke_api_port" mapstructure:"spoke_api_port"`
		// SpokeDoorPort is the port the spoke serves the registry, storage, telemetry and declarative
		// restore on (HTTPS, same host as Spoke)
		SpokeDoorPort string `json:"spoke_door_port" key:"spoke_door_port" yaml:"spoke_door_port" mapstructure:"spoke_door_port"`
	}

	K8s struct {
		// FallbackColdStart sets whether cedana-oci-runtime starts the container fresh (cold) when
		// its restore fails.
		FallbackColdStart bool `json:"fallback_cold_start" key:"fallback_cold_start" yaml:"fallback_cold_start" mapstructure:"fallback_cold_start"`
		// InstallDeps sets whether the helper's setup installs missing host packages. When false, it makes no package
		// changes and only reports them, with the commands that install them (e.g. to run in the node image).
		InstallDeps bool `json:"install_deps" key:"install_deps" yaml:"install_deps" mapstructure:"install_deps"`
		// Spoke is the gRPC address (host:port) of the cluster's spoke, which the helper connects to for
		// checkpoint requests
		Spoke string `json:"spoke" key:"spoke" yaml:"spoke" mapstructure:"spoke"`
		// SpokeCA is the path of the CA certificate that signed the spoke's, which the spoke publishes
		// in the cluster. The helper connects only to a spoke it can verify with it
		SpokeCA string `json:"spoke_ca" key:"spoke_ca" yaml:"spoke_ca" mapstructure:"spoke_ca"`
		// SpokeDoorPort is the port the spoke serves the registry, storage and telemetry on (HTTPS, same host as Spoke)
		SpokeDoorPort string `json:"spoke_door_port" key:"spoke_door_port" yaml:"spoke_door_port" mapstructure:"spoke_door_port"`
	}

	Checkpoint struct {
		// Dir is the default directory to store checkpoints
		// - "cedana://<path>" for Cedana-managed global storage (recommended)
		// - "s3://<path>" for your S3 storage
		// - "<path>" for node-local storage
		Dir string `json:"dir" key:"dir" yaml:"dir" mapstructure:"dir"`
		// Compression is the default compression for checkpoints (none, tar, gzip, lz4, zlib)
		Compression string `json:"compression" key:"compression" yaml:"compression" mapstructure:"compression"`
		// Streams specifies the number of parallel streams to use when checkpointing.
		// Default is 0 for no streaming, a minimum of 2 is required otherwise.
		Streams int32 `json:"streams" key:"streams" yaml:"streams" mapstructure:"streams"`
		// StreamMemoryLimit is how much memory (in MB) the streamer may use
		StreamMemoryLimit uint64 `json:"stream_memory_limit" key:"stream_memory_limit" yaml:"stream_memory_limit" mapstructure:"stream_memory_limit"`
		// Async defers checkpoint compression and upload (in case of remote dir) to the background, and causes
		// checkpoint request to return early, without storage metrics.
		Async bool `json:"async" key:"async" yaml:"async" mapstructure:"async"`
		// SigningKey is the path to a private key. If set, every checkpoint is signed with it. The
		// daemon creates it, and its public key at <path>.pub, if there is none.
		SigningKey string `json:"signing_key" key:"signing_key" yaml:"signing_key" mapstructure:"signing_key"`
		// TrustedKeys is the path to a public key file, or to a directory of them (*.pub), whose
		// checkpoints may be restored
		TrustedKeys string `json:"trusted_keys" key:"trusted_keys" yaml:"trusted_keys" mapstructure:"trusted_keys"`
		// Signing sets what a restore does with a checkpoint that is not signed by a trusted key, or was
		// changed since: "off" (default), "warn" logs it, "require" refuses. (GPU state: gpu.verify.)
		Signing string `json:"signing" key:"signing" yaml:"signing" mapstructure:"signing"`
	}

	DB struct {
		// Path is the local path to the database file. E.g. /tmp/cedana.db
		Path string `json:"path" key:"path" yaml:"path" mapstructure:"path"`
	}

	Profiling struct {
		// Enabled sets whether to show profiling information (timings are always recorded, as the operation's spans)
		Enabled bool `json:"enabled" key:"enabled" yaml:"enabled" mapstructure:"enabled"`
		// Detailed sets whether to show detailed profiling information
		Detailed bool `json:"detailed" key:"detailed" yaml:"detailed" mapstructure:"detailed"`
		// Precision sets the time precision when printing profiling information (auto, ns, us, ms, s)
		Precision string `json:"precision" key:"precision" yaml:"precision" mapstructure:"precision"`
		// Path is a file to also write profiling data to as JSON (whether or not Enabled)
		Path string `json:"path" key:"path" yaml:"path" mapstructure:"path"`
	}

	Client struct {
		// Wait for ready ensures client requests block if the daemon is not up yet
		WaitForReady bool `json:"wait_for_ready" key:"wait_for_ready" yaml:"wait_for_ready" mapstructure:"wait_for_ready"`
	}

	CRIU struct {
		// BinaryPath is a custom path to the CRIU binary
		BinaryPath string `json:"binary_path" key:"binary_path" yaml:"binary_path" mapstructure:"binary_path"`
		// LeaveRunning sets whether to leave the process running after checkpoint
		LeaveRunning bool `json:"leave_running" key:"leave_running" yaml:"leave_running" mapstructure:"leave_running"`
		// ManageCgroups sets the default cgroup C/R mode for CRIU (default, cg_none, props, soft, full, strict, ignore)
		ManageCgroups string `json:"manage_cgroups" key:"manage_cgroups" yaml:"manage_cgroups" mapstructure:"manage_cgroups"`
		// LogLevel sets the default log level for CRIU (1 - errors, 2 - warnings, 3 - info, 4 - debug)
		LogLevel int32 `json:"log_level" key:"log_level" yaml:"log_level" mapstructure:"log_level"`
		// ZeroElide omits all-zero shared memory and ghost file pages from the dump
		ZeroElide bool `json:"zero_elide" key:"zero_elide" yaml:"zero_elide" mapstructure:"zero_elide"`
		// ShmemDumpThreads sets how many threads scan and write shared memory segments
		ShmemDumpThreads int32 `json:"shmem_dump_threads" key:"shmem_dump_threads" yaml:"shmem_dump_threads" mapstructure:"shmem_dump_threads"`
	}

	GPU struct {
		// PoolSize is the number of warm GPU controllers to keep ready
		PoolSize int `json:"pool_size" key:"pool_size" yaml:"pool_size" mapstructure:"pool_size"`
		// LogDir is the directory for GPU controller and interception logs
		LogDir string `json:"log_dir" key:"log_dir" yaml:"log_dir" mapstructure:"log_dir"`
		// SockDir is the directory for GPU controller sockets
		SockDir string `json:"sock_dir" key:"sock_dir" yaml:"sock_dir" mapstructure:"sock_dir"`
		// ShmSize is the maximum size in bytes of each GPU controller's shared memory segment. Pages
		// beyond ShmCommit only use memory once touched.
		ShmSize int64 `json:"shm_size" key:"shm_size" yaml:"shm_size" mapstructure:"shm_size"`
		// ShmCommit is how much of the shared memory segment, in bytes, is backed up front
		ShmCommit int64 `json:"shm_commit" key:"shm_commit" yaml:"shm_commit" mapstructure:"shm_commit"`
		// ImageZeroCopy has the GPU worker map file-backed module/library images instead of copying them
		ImageZeroCopy bool `json:"image_zero_copy" key:"image_zero_copy" yaml:"image_zero_copy" mapstructure:"image_zero_copy"`
		// ImageForceFallback always copies images out of the app (for testing the fallback path)
		ImageForceFallback bool `json:"image_force_fallback" key:"image_force_fallback" yaml:"image_force_fallback" mapstructure:"image_force_fallback"`
		// DedupEnabled deduplicates GPU memory in checkpoints to make them smaller
		DedupEnabled bool `json:"dedup_enabled" key:"dedup_enabled" yaml:"dedup_enabled" mapstructure:"dedup_enabled"`
		// TemplatesEnabled checkpoints and restores CUDA graphs from templates
		TemplatesEnabled bool `json:"templates_enabled" key:"templates_enabled" yaml:"templates_enabled" mapstructure:"templates_enabled"`
		// DirectIO sets whether to read and write GPU checkpoints with O_DIRECT (on supported filesystems)
		DirectIO bool `json:"direct_io" key:"direct_io" yaml:"direct_io" mapstructure:"direct_io"`
		// DirectIOBtrfsNocow sets whether GPU checkpoint files on btrfs are marked NOCOW so O_DIRECT works there (turns off their data checksums)
		DirectIOBtrfsNocow bool `json:"direct_io_btrfs_nocow" key:"direct_io_btrfs_nocow" yaml:"direct_io_btrfs_nocow" mapstructure:"direct_io_btrfs_nocow"`
		// MemRingBufSize is the number of staging buffers used to restore GPU memory with O_DIRECT
		MemRingBufSize int `json:"mem_ring_buf_size" key:"mem_ring_buf_size" yaml:"mem_ring_buf_size" mapstructure:"mem_ring_buf_size"`
		// Debug stops the daemon from managing the GPU controller pool, so controllers can be started by hand
		Debug bool `json:"debug" key:"debug" yaml:"debug" mapstructure:"debug"`
		// RestoreNic is how a restored process's UCX contexts pick their RDMA NIC on this node (auto: the
		// rail closest to the GPU it now runs on; mapping: VLLM_GPU_NIC_PCIE_MAPPING's NIC; off: as
		// checkpointed). A workload's own CEDANA_GPU_RESTORE_NIC takes precedence.
		RestoreNic string `json:"restore_nic" key:"restore_nic" yaml:"restore_nic" mapstructure:"restore_nic"`
		// DeltaEnabled sets whether GPU checkpoints only save memory changed since the previous checkpoint
		DeltaEnabled bool `json:"delta_enabled" key:"delta_enabled" yaml:"delta_enabled" mapstructure:"delta_enabled"`
		// Verify sets whether restored GPU state is checked against the checkpoint (off; warn: log
		// mismatches; strict: fail the restore)
		Verify string `json:"verify" key:"verify" yaml:"verify" mapstructure:"verify"`
		// ProfilingEnabled has the GPU controller and the app write per-CUDA-call timings to LogDir on exit
		ProfilingEnabled bool `json:"profiling_enabled" key:"profiling_enabled" yaml:"profiling_enabled" mapstructure:"profiling_enabled"`
		// ComputeSanitizer runs restored GPU workers under compute-sanitizer
		ComputeSanitizer bool `json:"compute_sanitizer" key:"compute_sanitizer" yaml:"compute_sanitizer" mapstructure:"compute_sanitizer"`
		// ShmTmpfs has each GPU controller mount a huge-page-capable tmpfs on its shm directory, which
		// lets applications that set CEDANA_GPU_HOSTREG_THP restore their registered host memory on
		// huge pages
		ShmTmpfs bool `json:"shm_tmpfs" key:"shm_tmpfs" yaml:"shm_tmpfs" mapstructure:"shm_tmpfs"`
		// KeepWarm has the daemon keep one process holding the CUDA driver initialized, which takes
		// the driver's first-use cost (seconds on a multi-GPU node) off every restore. The driver's
		// kernel modules cannot be unloaded while the daemon runs with this on.
		KeepWarm bool `json:"keep_warm" key:"keep_warm" yaml:"keep_warm" mapstructure:"keep_warm"`
	}

	Plugins struct {
		// BinDir is the directory where plugin binaries are stored
		BinDir string `json:"bin_dir" key:"bin_dir" yaml:"bin_dir" mapstructure:"bin_dir"`
		// LibDir is the directory where plugin libraries are stored
		LibDir string `json:"lib_dir" key:"lib_dir" yaml:"lib_dir" mapstructure:"lib_dir"`
		// Builds is the build versions to list/download for plugins (release, alpha)
		Builds string `json:"builds" key:"builds" yaml:"builds" mapstructure:"builds"`
		// LocalSearchPath is a colon-separated list of local directories to search for locally built plugins
		LocalSearchPath string `json:"local_search_path" key:"local_search_path" yaml:"local_search_path" mapstructure:"local_search_path"`
	}

	AWS struct {
		// CredentialsMode selects the AWS credential provider (static, eksPodIdentity, or ambient)
		CredentialsMode string `json:"credentials_mode" key:"credentials_mode" yaml:"credentials_mode" mapstructure:"credentials_mode" env_aliases:"AWS_CREDENTIALS_MODE"`
		// AccessKeyID is the AWS access key ID
		AccessKeyID string `json:"access_key_id" key:"access_key_id" yaml:"access_key_id" mapstructure:"access_key_id" env_aliases:"AWS_ACCESS_KEY_ID"`
		// SecretAccessKey is the AWS secret access key
		SecretAccessKey string `json:"secret_access_key" key:"secret_access_key" yaml:"secret_access_key" mapstructure:"secret_access_key" env_aliases:"AWS_SECRET_ACCESS_KEY"`
		// Region is the AWS region to use (uses default region if not set)
		Region string `json:"region" key:"region" yaml:"region" mapstructure:"region" env_aliases:"AWS_REGION"`
		// Endpoint is a custom AWS endpoint to use (e.g. for S3-compatible storage)
		Endpoint string `json:"endpoint" key:"endpoint" yaml:"endpoint" mapstructure:"endpoint" env_aliases:"AWS_ENDPOINT"`
	}

	CSX struct {
		// SockAddr is the path of the CSX daemon's socket
		SockAddr string `json:"sock_addr" key:"sock_addr" yaml:"sock_addr" mapstructure:"sock_addr"`
	}
)

package config

// XXX: Config file should have a version field to manage future changes to schema

type (
	// Cedana configuration. Each of the below fields can also be set
	// through an environment variable with the same name, prefixed, and in uppercase. E.g.
	// `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. The `env_aliases` tag below specifies
	// alternative (alias) environment variable names (comma-separated).
	//
	// `make docs-gen` makes docs/get-started/configuration.md from the comments here, each of which
	// begins with its field's name.
	Config struct {
		// Address is where the daemon listens, and commands reach it: a socket's path for `unix`,
		// `<cid>:<port>` for `vsock`. Empty is `/run/cedana.sock` for `unix`
		Address string `json:"address" key:"address" yaml:"address" mapstructure:"address"`
		// Protocol is `unix`, or `vsock` in a virtual machine, whose host the daemon then takes as root
		Protocol string `json:"protocol" key:"protocol" yaml:"protocol" mapstructure:"protocol"`
		// AllowUsers lets every user of the machine run, checkpoint and restore processes of their own with
		// the daemon, with no more rights than they have. Root may do everything either way. Off on the nodes
		// of a cluster, where work goes through the scheduler
		AllowUsers bool `json:"allow_users" key:"allow_users" yaml:"allow_users" mapstructure:"allow_users"`
		// LogLevel is `trace`, `debug`, `info`, `warn` or `error`
		LogLevel string `json:"log_level" key:"log_level" yaml:"log_level" mapstructure:"log_level"`
		// LogLevelNoServer is the log level of a run or restore with `--no-server`, whose logs come between
		// the process's own output
		LogLevelNoServer string `json:"log_level_no_server" key:"log_level_no_server" yaml:"log_level_no_server" mapstructure:"log_level_no_server"`
		// Metrics is whether to send the logs and traces of every checkpoint and restore to the spoke, which
		// keeps them in the cluster
		Metrics bool `json:"metrics" key:"metrics" yaml:"metrics" mapstructure:"metrics" env_aliases:"CEDANA_METRICS_ENABLED"`

		// Door is the Unix socket where the node's helper serves the cluster's spoke (plugins, Cedana Storage,
		// logs and traces), which only root can open
		Door string `json:"door" key:"door" yaml:"door" mapstructure:"door"`

		// AccessKey is this machine's login to Cedana, for one that is in no cluster. `cedana login` keeps it in
		// `/etc/cedana/login.json`, which only root can read
		AccessKey string `json:"access_key" key:"access_key" yaml:"access_key" mapstructure:"access_key"`
		// CloudURL is where Cedana Cloud is
		CloudURL string `json:"cloud_url" key:"cloud_url" yaml:"cloud_url" mapstructure:"cloud_url"`

		// Checkpoint is how checkpoints are taken, and where they are kept
		Checkpoint Checkpoint `json:"checkpoint" key:"checkpoint" yaml:"checkpoint" mapstructure:"checkpoint"`
		// DB is the daemon's database of jobs
		DB DB `json:"db" key:"db" yaml:"db" mapstructure:"db"`
		// Profiling is how commands show the time each step took
		Profiling Profiling `json:"profiling" key:"profiling" yaml:"profiling" mapstructure:"profiling"`
		// Client is how commands reach the daemon
		Client Client `json:"client" key:"client" yaml:"client" mapstructure:"client"`
		// CRIU is how CRIU checkpoints and restores everything but the GPU's state
		CRIU CRIU `json:"criu" key:"criu" yaml:"criu" mapstructure:"criu"`
		// GPU is how the GPU plugin works
		GPU GPU `json:"gpu" key:"gpu" yaml:"gpu" mapstructure:"gpu"`
		// Plugins is where plugins come from, and where they are installed
		Plugins Plugins `json:"plugins" key:"plugins" yaml:"plugins" mapstructure:"plugins"`
		// Slurm is for the nodes of a SLURM cluster, where the installer writes most of it
		Slurm Slurm `json:"slurm" key:"slurm" yaml:"slurm" mapstructure:"slurm"`
		// K8s is for the nodes of a Kubernetes cluster, where the Helm chart sets it
		K8s K8s `json:"k8s" key:"k8s" yaml:"k8s" mapstructure:"k8s"`

		// AWS is the login for S3 storage
		AWS AWS `json:"aws" key:"aws" yaml:"aws" mapstructure:"aws"`
		// CSX is Cedana Storage Express
		CSX CSX `json:"csx" key:"csx" yaml:"csx" mapstructure:"csx"`
	}

	Slurm struct {
		// Unprivileged runs each job's monitor as the job's user, with only the capabilities `CAP_SYS_PTRACE`
		// and `CAP_CHECKPOINT_RESTORE`. When `false`, the monitor is root and the checkpoint is given to the
		// job's user, so the storage must let root write and change ownership. `cedana-slurm setup` writes it
		// on the SPANK plugin's line in `plugstack.conf`
		Unprivileged bool `json:"unprivileged" key:"unprivileged" yaml:"unprivileged" mapstructure:"unprivileged"`
		// Spoke is the gRPC address (`<host>:<port>`) of the cluster's spoke
		Spoke string `json:"spoke" key:"spoke" yaml:"spoke" mapstructure:"spoke"`
		// SpokeCA is the path of the CA certificate that signed the spoke's. The helper fetches it from the
		// spoke, and trusts it once MUNGE says the spoke's root vouched for it
		SpokeCA string `json:"spoke_ca" key:"spoke_ca" yaml:"spoke_ca" mapstructure:"spoke_ca"`
		// SpokeAPIPort is the port of the spoke's API (HTTPS, on the same host), which serves its CA
		SpokeAPIPort string `json:"spoke_api_port" key:"spoke_api_port" yaml:"spoke_api_port" mapstructure:"spoke_api_port"`
		// SpokeDoorPort is the port the spoke serves the registry, storage, telemetry and declarative restore
		// on (HTTPS, on the same host)
		SpokeDoorPort string `json:"spoke_door_port" key:"spoke_door_port" yaml:"spoke_door_port" mapstructure:"spoke_door_port"`
	}

	K8s struct {
		// FallbackColdStart starts a container fresh when its restore fails, instead of failing the pod
		FallbackColdStart bool `json:"fallback_cold_start" key:"fallback_cold_start" yaml:"fallback_cold_start" mapstructure:"fallback_cold_start"`
		// InstallDeps installs the host packages that are missing when the helper sets a node up. When
		// `false`, it changes no packages and only logs them, with the commands that install them
		InstallDeps bool `json:"install_deps" key:"install_deps" yaml:"install_deps" mapstructure:"install_deps"`
		// Spoke is the gRPC address (`<host>:<port>`) of the cluster's spoke
		Spoke string `json:"spoke" key:"spoke" yaml:"spoke" mapstructure:"spoke"`
		// SpokeCA is the path of the CA certificate that signed the spoke's, which the spoke publishes in the
		// cluster. The helper connects only to a spoke it can verify with it
		SpokeCA string `json:"spoke_ca" key:"spoke_ca" yaml:"spoke_ca" mapstructure:"spoke_ca"`
		// SpokeDoorPort is the port the spoke serves the registry, storage and telemetry on (HTTPS, on the
		// same host)
		SpokeDoorPort string `json:"spoke_door_port" key:"spoke_door_port" yaml:"spoke_door_port" mapstructure:"spoke_door_port"`
	}

	Checkpoint struct {
		// Dir is where checkpoints go, unless a command names another place:
		// - `cedana://<path>`: storage Cedana runs
		// - `s3://<bucket>/<path>`: your own S3 storage
		// - `csx://`: Cedana Storage Express
		// - `<path>`: a directory on this machine, or one it shares
		Dir string `json:"dir" key:"dir" yaml:"dir" mapstructure:"dir"`
		// Compression is `none`, `tar`, `lz4`, `gzip` or `zlib`
		Compression string `json:"compression" key:"compression" yaml:"compression" mapstructure:"compression"`
		// Streams is how many parallel streams to write and read checkpoints with, at least 2. 0 doesn't
		// stream
		Streams int32 `json:"streams" key:"streams" yaml:"streams" mapstructure:"streams"`
		// StreamMemoryLimit is the most memory streaming may use, in MB
		StreamMemoryLimit uint64 `json:"stream_memory_limit" key:"stream_memory_limit" yaml:"stream_memory_limit" mapstructure:"stream_memory_limit"`
		// Async compresses and uploads after the checkpoint is taken: the command returns sooner, without
		// saying how long that took. The checkpoint can be restored only once it is done
		Async bool `json:"async" key:"async" yaml:"async" mapstructure:"async"`
		// SigningKey is the path of a private key. If set, every checkpoint is signed with it. The daemon
		// creates it, and its public key at `<path>.pub`, if there is none
		SigningKey string `json:"signing_key" key:"signing_key" yaml:"signing_key" mapstructure:"signing_key"`
		// TrustedKeys is the path of a public key, or of a directory of them (`*.pub`), whose checkpoints may
		// be restored
		TrustedKeys string `json:"trusted_keys" key:"trusted_keys" yaml:"trusted_keys" mapstructure:"trusted_keys"`
		// Signing is what a restore does with a checkpoint that no trusted key signed, or that was changed
		// since: nothing (empty or `off`), log it (`warn`) or refuse (`require`). For the GPU's state see
		// `gpu.verify`
		Signing string `json:"signing" key:"signing" yaml:"signing" mapstructure:"signing"`
	}

	DB struct {
		// Path is the database's file
		Path string `json:"path" key:"path" yaml:"path" mapstructure:"path"`
	}

	Profiling struct {
		// Enabled shows what a checkpoint or restore spent its time on, after the command. It is recorded
		// either way
		Enabled bool `json:"enabled" key:"enabled" yaml:"enabled" mapstructure:"enabled"`
		// Detailed also shows each step, not only the total of each plugin
		Detailed bool `json:"detailed" key:"detailed" yaml:"detailed" mapstructure:"detailed"`
		// Precision is `auto`, `ns`, `us`, `ms` or `s`
		Precision string `json:"precision" key:"precision" yaml:"precision" mapstructure:"precision"`
		// Path is a file to write it to as JSON, whether or not it is shown
		Path string `json:"path" key:"path" yaml:"path" mapstructure:"path"`
	}

	Client struct {
		// WaitForReady has commands wait for a daemon that isn't up yet, instead of failing
		WaitForReady bool `json:"wait_for_ready" key:"wait_for_ready" yaml:"wait_for_ready" mapstructure:"wait_for_ready"`
	}

	CRIU struct {
		// BinaryPath is another CRIU to use than the plugin's
		BinaryPath string `json:"binary_path" key:"binary_path" yaml:"binary_path" mapstructure:"binary_path"`
		// LeaveRunning leaves a process running after its checkpoint
		LeaveRunning bool `json:"leave_running" key:"leave_running" yaml:"leave_running" mapstructure:"leave_running"`
		// ManageCgroups is what CRIU does with cgroups, unless a command says: `default`, `cg_none`, `props`,
		// `soft`, `full`, `strict` or `ignore`
		ManageCgroups string `json:"manage_cgroups" key:"manage_cgroups" yaml:"manage_cgroups" mapstructure:"manage_cgroups"`
		// LogLevel is CRIU's: 1 (errors), 2 (warnings), 3 (info) or 4 (debug)
		LogLevel int32 `json:"log_level" key:"log_level" yaml:"log_level" mapstructure:"log_level"`
		// ZeroElide leaves all-zero shared memory and ghost file pages out of checkpoints. They are zeros
		// again after a restore
		ZeroElide bool `json:"zero_elide" key:"zero_elide" yaml:"zero_elide" mapstructure:"zero_elide"`
		// ShmemDumpThreads is how many threads save shared memory
		ShmemDumpThreads int32 `json:"shmem_dump_threads" key:"shmem_dump_threads" yaml:"shmem_dump_threads" mapstructure:"shmem_dump_threads"`
	}

	GPU struct {
		// PoolSize is how many GPU controllers to keep ready. Starts and restores are faster, for some memory
		// each
		PoolSize int `json:"pool_size" key:"pool_size" yaml:"pool_size" mapstructure:"pool_size"`
		// LogDir is where GPU controllers and the interception library log
		LogDir string `json:"log_dir" key:"log_dir" yaml:"log_dir" mapstructure:"log_dir"`
		// SockDir is where GPU controllers have their sockets
		SockDir string `json:"sock_dir" key:"sock_dir" yaml:"sock_dir" mapstructure:"sock_dir"`
		// ShmSize is the most shared memory a GPU controller may use, in bytes. What is beyond
		// `gpu.shm_commit` only takes memory once used
		ShmSize int64 `json:"shm_size" key:"shm_size" yaml:"shm_size" mapstructure:"shm_size"`
		// ShmCommit is how much of it to reserve at the start, in bytes
		ShmCommit int64 `json:"shm_commit" key:"shm_commit" yaml:"shm_commit" mapstructure:"shm_commit"`
		// ImageZeroCopy has the GPU worker map CUDA modules and libraries from their files, instead of copying
		// them
		ImageZeroCopy bool `json:"image_zero_copy" key:"image_zero_copy" yaml:"image_zero_copy" mapstructure:"image_zero_copy"`
		// ImageForceFallback always copies them, to test that
		ImageForceFallback bool `json:"image_force_fallback" key:"image_force_fallback" yaml:"image_force_fallback" mapstructure:"image_force_fallback"`
		// DedupEnabled leaves duplicate GPU memory out of checkpoints
		DedupEnabled bool `json:"dedup_enabled" key:"dedup_enabled" yaml:"dedup_enabled" mapstructure:"dedup_enabled"`
		// TemplatesEnabled saves and restores CUDA graphs from templates
		TemplatesEnabled bool `json:"templates_enabled" key:"templates_enabled" yaml:"templates_enabled" mapstructure:"templates_enabled"`
		// DirectIO reads and writes GPU checkpoints with `O_DIRECT`, past the page cache, where the filesystem
		// can
		DirectIO bool `json:"direct_io" key:"direct_io" yaml:"direct_io" mapstructure:"direct_io"`
		// DirectIOBtrfsNocow marks GPU checkpoint files on btrfs NOCOW so that `O_DIRECT` works there, which
		// turns off btrfs's checksums of them
		DirectIOBtrfsNocow bool `json:"direct_io_btrfs_nocow" key:"direct_io_btrfs_nocow" yaml:"direct_io_btrfs_nocow" mapstructure:"direct_io_btrfs_nocow"`
		// MemRingBufSize is how many buffers GPU memory is restored through with `O_DIRECT`
		MemRingBufSize int `json:"mem_ring_buf_size" key:"mem_ring_buf_size" yaml:"mem_ring_buf_size" mapstructure:"mem_ring_buf_size"`
		// Debug leaves the GPU controllers to be started by hand
		Debug bool `json:"debug" key:"debug" yaml:"debug" mapstructure:"debug"`
		// RestoreNic is which RDMA card a restored process's UCX contexts use: `auto` (the closest to the GPU
		// it now runs on), `mapping` (the one `VLLM_GPU_NIC_PCIE_MAPPING` names) or `off` (as checkpointed). A
		// workload's own `CEDANA_GPU_RESTORE_NIC` comes first
		RestoreNic string `json:"restore_nic" key:"restore_nic" yaml:"restore_nic" mapstructure:"restore_nic"`
		// DeltaEnabled saves only the GPU memory changed since the previous checkpoint
		DeltaEnabled bool `json:"delta_enabled" key:"delta_enabled" yaml:"delta_enabled" mapstructure:"delta_enabled"`
		// Verify compares the restored GPU state with the checkpoint: `off`, `warn` (log a difference) or
		// `strict` (fail the restore)
		Verify string `json:"verify" key:"verify" yaml:"verify" mapstructure:"verify"`
		// ProfilingEnabled writes how long each CUDA call took to `gpu.log_dir`, when a GPU controller or its
		// application ends
		ProfilingEnabled bool `json:"profiling_enabled" key:"profiling_enabled" yaml:"profiling_enabled" mapstructure:"profiling_enabled"`
		// ComputeSanitizer runs restored GPU workers under `compute-sanitizer`, to debug them
		ComputeSanitizer bool `json:"compute_sanitizer" key:"compute_sanitizer" yaml:"compute_sanitizer" mapstructure:"compute_sanitizer"`
		// ShmTmpfs has each GPU controller mount a tmpfs that can use huge pages on its shared memory's
		// directory. Applications that set `CEDANA_GPU_HOSTREG_THP` then get their registered host memory back
		// on huge pages
		ShmTmpfs bool `json:"shm_tmpfs" key:"shm_tmpfs" yaml:"shm_tmpfs" mapstructure:"shm_tmpfs"`
		// KeepWarm keeps one process holding the CUDA driver initialized, which takes the driver's first-use
		// cost (seconds on a node with several GPUs) off every restore. The driver's kernel modules can't be
		// unloaded while the daemon runs with this on
		KeepWarm bool `json:"keep_warm" key:"keep_warm" yaml:"keep_warm" mapstructure:"keep_warm"`
	}

	Plugins struct {
		// BinDir is where the plugins' binaries are
		BinDir string `json:"bin_dir" key:"bin_dir" yaml:"bin_dir" mapstructure:"bin_dir"`
		// LibDir is where the plugins' libraries are
		LibDir string `json:"lib_dir" key:"lib_dir" yaml:"lib_dir" mapstructure:"lib_dir"`
		// Builds is which builds to list and install: `release`, or `alpha` for those of branches
		Builds string `json:"builds" key:"builds" yaml:"builds" mapstructure:"builds"`
		// LocalSearchPath is where to look for plugins built locally: directories, separated by colons
		LocalSearchPath string `json:"local_search_path" key:"local_search_path" yaml:"local_search_path" mapstructure:"local_search_path"`
	}

	AWS struct {
		// CredentialsMode is `static` (the keys below), `eksPodIdentity` or `ambient` (whatever the AWS
		// default chain finds, such as the machine's role)
		CredentialsMode string `json:"credentials_mode" key:"credentials_mode" yaml:"credentials_mode" mapstructure:"credentials_mode" env_aliases:"AWS_CREDENTIALS_MODE"`
		// AccessKeyID is the access key's id
		AccessKeyID string `json:"access_key_id" key:"access_key_id" yaml:"access_key_id" mapstructure:"access_key_id" env_aliases:"AWS_ACCESS_KEY_ID"`
		// SecretAccessKey is the access key's secret
		SecretAccessKey string `json:"secret_access_key" key:"secret_access_key" yaml:"secret_access_key" mapstructure:"secret_access_key" env_aliases:"AWS_SECRET_ACCESS_KEY"`
		// Region is the bucket's. Empty is the default region
		Region string `json:"region" key:"region" yaml:"region" mapstructure:"region" env_aliases:"AWS_REGION"`
		// Endpoint is the address of other S3-compatible storage. Empty is AWS's
		Endpoint string `json:"endpoint" key:"endpoint" yaml:"endpoint" mapstructure:"endpoint" env_aliases:"AWS_ENDPOINT"`
	}

	CSX struct {
		// SockAddr is the path of the CSX daemon's socket
		SockAddr string `json:"sock_addr" key:"sock_addr" yaml:"sock_addr" mapstructure:"sock_addr"`
	}
)

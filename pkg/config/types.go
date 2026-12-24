package config

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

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
		// Metrics is whether to enable metrics collection and observability
		Metrics bool `json:"metrics" key:"metrics" yaml:"metrics" mapstructure:"metrics" env_aliases:"CEDANA_METRICS_ENABLED"`

		// Connection settings
		Connection Connection `json:"connection" key:"connection" yaml:"connection" mapstructure:"connection"`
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
		// Unprivileged uses an embedded cedana instance for dump instead of the cedana daemon.
		// Requires CAP_SYS_PTRACE,CAP_DAC_READ_SEARCH,CAP_CHECKPOINT_RESTORE on the cedana-slurm binary.
		// Can also be set with CEDANA_SLURM_UNPRIVILEGED=1.
		Unprivileged bool `json:"unprivileged" key:"unprivileged" yaml:"unprivileged" mapstructure:"unprivileged"`
		// Apptainer enables Apptainer/Singularity checkpoint/restore in SLURM jobs when paired with
		// ApptainerAllowChrootFallback in root-owned /etc/cedana/config.json (default false).
		Apptainer *bool `json:"apptainer" key:"apptainer" yaml:"apptainer" mapstructure:"apptainer"`
		// ApptainerAllowChrootFallback explicitly opts in to Wave 1 chroot-fallback Apptainer C/R
		// in root-owned /etc/cedana/config.json (default false).
		ApptainerAllowChrootFallback *bool `json:"apptainer_allow_chroot_fallback" key:"apptainer_allow_chroot_fallback" yaml:"apptainer_allow_chroot_fallback" mapstructure:"apptainer_allow_chroot_fallback"`
		// DBHost is the hostname of the slurmdbd database server
		DBHost string `json:"db_host" key:"db_host" yaml:"db_host" mapstructure:"db_host"`
		// DBSocket is the socket path of the slurmdbd database server (if using UNIX socket connection)
		DBSocket string `json:"db_socket" key:"db_socket" yaml:"db_socket" mapstructure:"db_socket"`
		// DBPort is the port of the slurmdbd database server
		DBPort int `json:"db_port" key:"db_port" yaml:"db_port" mapstructure:"db_port"`
		// DBName is the name of the slurmdbd database to connect to
		DBName string `json:"db_name" key:"db_name" yaml:"db_name" mapstructure:"db_name"`
	}

	K8s struct {
		// FallbackColdStart sets whether the containerd runtime shim should fall back to a normal (cold) start
		// of the container if the cedana restore fails for some reason.
		FallbackColdStart bool `json:"fallback_cold_start" key:"fallback_cold_start" yaml:"fallback_cold_start" mapstructure:"fallback_cold_start"`
		// InstallDeps sets whether the helper's setup installs missing host packages. When false, it makes no package
		// changes and only reports them, with the commands that install them (e.g. to run in the node image).
		InstallDeps bool `json:"install_deps" key:"install_deps" yaml:"install_deps" mapstructure:"install_deps"`
		// Transport is how the helper receives checkpoint requests: "rmq" (default) from the
		// propagator's broker, or "poll" over HTTP from an in-cluster spoke
		Transport string `json:"transport" key:"transport" yaml:"transport" mapstructure:"transport"`
	}

	Connection struct {
		// URL is your unique Cedana endpoint URL
		URL string `json:"url" key:"url" yaml:"url" mapstructure:"url" env_aliases:"CEDANA_URL"`
		// AuthToken is your authentication token for the Cedana endpoint
		AuthToken string `json:"auth_token" key:"auth_token" yaml:"auth_token" mapstructure:"auth_token" env_aliases:"CEDANA_AUTH_TOKEN"`
		// ClusterID is the cluster ID (for SLURM/K8s)
		ClusterID string `json:"cluster_id" key:"cluster_id" yaml:"cluster_id" mapstructure:"cluster_id" env_aliases:"CEDANA_CLUSTER_ID"`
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
		// checkpoint request to return early.
		Async bool `json:"async" key:"async" yaml:"async" mapstructure:"async"`
		// SigningKey is the path to a private key (see `cedana checkpoint keygen`). If set, every
		// checkpoint is signed with it.
		SigningKey string `json:"signing_key" key:"signing_key" yaml:"signing_key" mapstructure:"signing_key"`
		// TrustedKeys is the path to a public key file, or to a directory of them (*.pub), whose
		// checkpoints may be restored
		TrustedKeys string `json:"trusted_keys" key:"trusted_keys" yaml:"trusted_keys" mapstructure:"trusted_keys"`
		// Signing sets what a restore does with a checkpoint that is not signed by a trusted key, or was
		// changed since: "off" (default), "warn" logs it, "require" refuses. (GPU state: gpu.verify.)
		Signing string `json:"signing" key:"signing" yaml:"signing" mapstructure:"signing"`
	}

	DB struct {
		// Remote sets whether to also store jobs and checkpoints in the Cedana remote database
		Remote bool `json:"remote" key:"remote"  yaml:"remote" mapstructure:"remote" env_aliases:"CEDANA_REMOTE"`
		// Path is the local path to the database file. E.g. /tmp/cedana.db
		Path string `json:"path" key:"path" yaml:"path" mapstructure:"path"`
	}

	Profiling struct {
		// Enabled sets whether to enable and show profiling information
		Enabled bool `json:"enabled" key:"enabled" yaml:"enabled" mapstructure:"enabled"`
		// Detailed sets whether to show detailed profiling information
		Detailed bool `json:"detailed" key:"detailed" yaml:"detailed" mapstructure:"detailed"`
		// Precision sets the time precision when printing profiling information (auto, ns, us, ms, s)
		Precision string `json:"precision" key:"precision" yaml:"precision" mapstructure:"precision"`
		// Path is a file to also write profiling data to as JSON (if enabled)
		Path string `json:"path" key:"path" yaml:"path" mapstructure:"path"`
	}

	Client struct {
		// Wait for ready ensures client requests block if the daemon is not up yet
		WaitForReady bool `json:"wait_for_ready" key:"wait_for_ready" yaml:"wait_for_ready" mapstructure:"wait_for_ready" env_aliases:"CEDANA_WAIT_FOR_READY"`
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
		LibDir string `json:"lib_dir" key:"lib_dir" yaml:"lib_dir" mapstructure:"lib_dir" env_aliases:"CEDANA_PLUGINS_LIB_DIR"`
		// Builds is the build versions to list/download for plugins (release, alpha)
		Builds string `json:"builds" key:"builds" yaml:"builds" mapstructure:"builds" env_aliases:"CEDANA_PLUGINS_BUILD"`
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

var (
	apptainerConfigPath     = filepath.Join(DIR_PATH, FILE_NAME+"."+FILE_TYPE)
	apptainerConfigOwnerUID = uint32(0)
)

// SetApptainerConfigForTest overrides the fixed root-owned config path and expected
// owner UID used by Slurm.ApptainerEnabled, returning a restore function.
func SetApptainerConfigForTest(path string, ownerUID uint32) func() {
	origPath, origUID := apptainerConfigPath, apptainerConfigOwnerUID
	apptainerConfigPath = path
	apptainerConfigOwnerUID = ownerUID
	return func() {
		apptainerConfigPath = origPath
		apptainerConfigOwnerUID = origUID
	}
}

// ApptainerEnabled reports whether the Wave 1 Apptainer integration is explicitly enabled
// by the node administrator in the fixed root-owned /etc/cedana/config.json file (both
// slurm.apptainer and slurm.apptainer_allow_chroot_fallback must be true).
//
// It intentionally reads /etc/cedana/config.json directly rather than Viper so environment
// variables, --config-dir, CEDANA_CONFIG_DIR, and --config '<inline JSON>' cannot enable
// Apptainer support.
func (s Slurm) ApptainerEnabled() bool {
	return readTrustedApptainerOptIn(apptainerConfigPath, apptainerConfigOwnerUID)
}

func readTrustedApptainerOptIn(path string, ownerUID uint32) bool {
	dir := filepath.Dir(path)
	var dirSt syscall.Stat_t
	if err := syscall.Lstat(dir, &dirSt); err != nil {
		return false
	}
	if (dirSt.Mode&syscall.S_IFMT) != syscall.S_IFDIR || dirSt.Uid != ownerUID || (dirSt.Mode&0o022) != 0 {
		return false
	}

	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()

	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return false
	}
	if (st.Mode&syscall.S_IFMT) != syscall.S_IFREG || st.Uid != ownerUID || (st.Mode&0o022) != 0 {
		return false
	}

	raw, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return false
	}
	var parsed struct {
		Slurm struct {
			Apptainer                    *bool `json:"apptainer"`
			ApptainerAllowChrootFallback *bool `json:"apptainer_allow_chroot_fallback"`
		} `json:"slurm"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return false
	}
	return parsed.Slurm.Apptainer != nil && *parsed.Slurm.Apptainer &&
		parsed.Slurm.ApptainerAllowChrootFallback != nil && *parsed.Slurm.ApptainerAllowChrootFallback
}

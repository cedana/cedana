# Configuration

Cedana configuration lives in `/etc/cedana/config.json`. You can initialize this file with default values by using the `--init-config` flag (e.g. `sudo cedana daemon start --init-config`). Any configuration in environment variables will override the default values when this file is initialized. You may also merge currently set environment variables into an existing configuration file with the `--merge-config` flag (e.g. `sudo cedana daemon start --merge-config`). The file is created readable by every user, and holds whatever those variables do: keep secrets out of it, or make it readable by root alone.

Use another directory for the file with `--config-dir` or `CEDANA_CONFIG_DIR`. The `--config` flag takes a JSON string that is merged over the file for that one command.

## Environment variables

Every setting has an environment variable, listed with it below: `CEDANA_`, then its name in uppercase, with `_` for each dot. They override the configuration file, and `--config`.

## Settings

| Setting | Default | Meaning |
| --- | --- | --- |
| `address`<br>`CEDANA_ADDRESS` |  | Where the daemon listens, and commands reach it: a socket's path for `unix`, `<cid>:<port>` for `vsock`. Empty is `/run/cedana.sock` for `unix`. |
| `protocol`<br>`CEDANA_PROTOCOL` | `unix` | `unix`, or `vsock` in a virtual machine, whose host the daemon then takes as root |
| `allow_users`<br>`CEDANA_ALLOW_USERS` | `true` | Lets every user of the machine run, checkpoint and restore processes of their own with the daemon, with no more rights than they have. Root may do everything either way. Off on the nodes of a cluster, where work goes through the scheduler. |
| `log_level`<br>`CEDANA_LOG_LEVEL` | `info` | `trace`, `debug`, `info`, `warn` or `error` |
| `log_level_no_server`<br>`CEDANA_LOG_LEVEL_NO_SERVER` | `warn` | The log level of a run or restore with `--no-server`, whose logs come between the process's own output |
| `metrics`<br>`CEDANA_METRICS`<br>`CEDANA_METRICS_ENABLED` | `false` | Whether to send the logs and traces of every checkpoint and restore to the spoke, which keeps them in the cluster |
| `door`<br>`CEDANA_DOOR` | `/run/cedana/door.sock` | The Unix socket where the node's helper serves the cluster's spoke (plugins, Cedana Storage, logs and traces), which only root can open |
| `access_key`<br>`CEDANA_ACCESS_KEY` |  | This machine's login to Cedana, for one that is in no cluster. `cedana login` keeps it in `/etc/cedana/login.json`, which only root can read. |
| `cloud_url`<br>`CEDANA_CLOUD_URL` | `https://cloud.cedana.ai` | Where Cedana Cloud is |

## checkpoint

How checkpoints are taken, and where they are kept.

| Setting | Default | Meaning |
| --- | --- | --- |
| `checkpoint.dir`<br>`CEDANA_CHECKPOINT_DIR` | `/tmp` | Where checkpoints go, unless a command names another place:<br>- `cedana://<path>`: storage Cedana runs<br>- `s3://<bucket>/<path>`: your own S3 storage<br>- `csx://`: Cedana Storage Express<br>- `<path>`: a directory on this machine, or one it shares |
| `checkpoint.compression`<br>`CEDANA_CHECKPOINT_COMPRESSION` | `none` | `none`, `tar`, `lz4`, `gzip` or `zlib` |
| `checkpoint.streams`<br>`CEDANA_CHECKPOINT_STREAMS` | `0` | How many parallel streams to write and read checkpoints with, at least 2. 0 doesn't stream. |
| `checkpoint.stream_memory_limit`<br>`CEDANA_CHECKPOINT_STREAM_MEMORY_LIMIT` | `4000` | The most memory streaming may use, in MB |
| `checkpoint.async`<br>`CEDANA_CHECKPOINT_ASYNC` | `false` | Compresses and uploads after the checkpoint is taken: the command returns sooner, without saying how long that took. The checkpoint can be restored only once it is done. |
| `checkpoint.signing_key`<br>`CEDANA_CHECKPOINT_SIGNING_KEY` |  | The path of a private key. If set, every checkpoint is signed with it. The daemon creates it, and its public key at `<path>.pub`, if there is none. |
| `checkpoint.trusted_keys`<br>`CEDANA_CHECKPOINT_TRUSTED_KEYS` |  | The path of a public key, or of a directory of them (`*.pub`), whose checkpoints may be restored |
| `checkpoint.signing`<br>`CEDANA_CHECKPOINT_SIGNING` |  | What a restore does with a checkpoint that no trusted key signed, or that was changed since: nothing (empty or `off`), log it (`warn`) or refuse (`require`). For the GPU's state see `gpu.verify`. |

## db

The daemon's database of jobs.

| Setting | Default | Meaning |
| --- | --- | --- |
| `db.path`<br>`CEDANA_DB_PATH` | `/tmp/cedana.db` | The database's file |

## profiling

How commands show the time each step took.

| Setting | Default | Meaning |
| --- | --- | --- |
| `profiling.enabled`<br>`CEDANA_PROFILING_ENABLED` | `true` | Shows what a checkpoint or restore spent its time on, after the command. It is recorded either way. |
| `profiling.detailed`<br>`CEDANA_PROFILING_DETAILED` | `true` | Also shows each step, not only the total of each plugin |
| `profiling.precision`<br>`CEDANA_PROFILING_PRECISION` | `auto` | `auto`, `ns`, `us`, `ms` or `s` |
| `profiling.path`<br>`CEDANA_PROFILING_PATH` |  | A file to write it to as JSON, whether or not it is shown |

## client

How commands reach the daemon.

| Setting | Default | Meaning |
| --- | --- | --- |
| `client.wait_for_ready`<br>`CEDANA_CLIENT_WAIT_FOR_READY` | `false` | Has commands wait for a daemon that isn't up yet, instead of failing |

## criu

How CRIU checkpoints and restores everything but the GPU's state.

| Setting | Default | Meaning |
| --- | --- | --- |
| `criu.binary_path`<br>`CEDANA_CRIU_BINARY_PATH` |  | Another CRIU to use than the plugin's |
| `criu.leave_running`<br>`CEDANA_CRIU_LEAVE_RUNNING` | `false` | Leaves a process running after its checkpoint |
| `criu.manage_cgroups`<br>`CEDANA_CRIU_MANAGE_CGROUPS` | `ignore` | What CRIU does with cgroups, unless a command says: `default`, `cg_none`, `props`, `soft`, `full`, `strict` or `ignore` |
| `criu.log_level`<br>`CEDANA_CRIU_LOG_LEVEL` | `2` | CRIU's: 1 (errors), 2 (warnings), 3 (info) or 4 (debug) |
| `criu.zero_elide`<br>`CEDANA_CRIU_ZERO_ELIDE` | `false` | Leaves all-zero shared memory and ghost file pages out of checkpoints. They are zeros again after a restore. |
| `criu.shmem_dump_threads`<br>`CEDANA_CRIU_SHMEM_DUMP_THREADS` | `0` | How many threads save shared memory |

## gpu

How the GPU plugin works.

| Setting | Default | Meaning |
| --- | --- | --- |
| `gpu.pool_size`<br>`CEDANA_GPU_POOL_SIZE` | `0` | How many GPU controllers to keep ready. Starts and restores are faster, for some memory each. |
| `gpu.log_dir`<br>`CEDANA_GPU_LOG_DIR` | `/tmp` | Where GPU controllers and the interception library log |
| `gpu.sock_dir`<br>`CEDANA_GPU_SOCK_DIR` | `/tmp` | Where GPU controllers have their sockets |
| `gpu.shm_size`<br>`CEDANA_GPU_SHM_SIZE` | `8589934592` | The most shared memory a GPU controller may use, in bytes. What is beyond `gpu.shm_commit` only takes memory once used. |
| `gpu.shm_commit`<br>`CEDANA_GPU_SHM_COMMIT` | `536870912` | How much of it to reserve at the start, in bytes |
| `gpu.image_zero_copy`<br>`CEDANA_GPU_IMAGE_ZERO_COPY` | `true` | Has the GPU worker map CUDA modules and libraries from their files, instead of copying them |
| `gpu.image_force_fallback`<br>`CEDANA_GPU_IMAGE_FORCE_FALLBACK` | `false` | Always copies them, to test that |
| `gpu.dedup_enabled`<br>`CEDANA_GPU_DEDUP_ENABLED` | `true` | Leaves duplicate GPU memory out of checkpoints |
| `gpu.templates_enabled`<br>`CEDANA_GPU_TEMPLATES_ENABLED` | `false` | Saves and restores CUDA graphs from templates |
| `gpu.direct_io`<br>`CEDANA_GPU_DIRECT_IO` | `true` | Reads and writes GPU checkpoints with `O_DIRECT`, past the page cache, where the filesystem can |
| `gpu.direct_io_btrfs_nocow`<br>`CEDANA_GPU_DIRECT_IO_BTRFS_NOCOW` | `true` | Marks GPU checkpoint files on btrfs NOCOW so that `O_DIRECT` works there, which turns off btrfs's checksums of them |
| `gpu.mem_ring_buf_size`<br>`CEDANA_GPU_MEM_RING_BUF_SIZE` | `8` | How many buffers GPU memory is restored through with `O_DIRECT` |
| `gpu.debug`<br>`CEDANA_GPU_DEBUG` | `false` | Leaves the GPU controllers to be started by hand |
| `gpu.restore_nic`<br>`CEDANA_GPU_RESTORE_NIC` | `auto` | Which RDMA card a restored process's UCX contexts use: `auto` (the closest to the GPU it now runs on), `mapping` (the one `VLLM_GPU_NIC_PCIE_MAPPING` names) or `off` (as checkpointed). A workload's own `CEDANA_GPU_RESTORE_NIC` comes first. |
| `gpu.delta_enabled`<br>`CEDANA_GPU_DELTA_ENABLED` | `false` | Saves only the GPU memory changed since the previous checkpoint |
| `gpu.verify`<br>`CEDANA_GPU_VERIFY` | `off` | Compares the restored GPU state with the checkpoint: `off`, `warn` (log a difference) or `strict` (fail the restore) |
| `gpu.profiling_enabled`<br>`CEDANA_GPU_PROFILING_ENABLED` | `false` | Writes how long each CUDA call took to `gpu.log_dir`, when a GPU controller or its application ends |
| `gpu.compute_sanitizer`<br>`CEDANA_GPU_COMPUTE_SANITIZER` | `false` | Runs restored GPU workers under `compute-sanitizer`, to debug them |
| `gpu.shm_tmpfs`<br>`CEDANA_GPU_SHM_TMPFS` | `false` | Has each GPU controller mount a tmpfs that can use huge pages on its shared memory's directory. Applications that set `CEDANA_GPU_HOSTREG_THP` then get their registered host memory back on huge pages. |
| `gpu.keep_warm`<br>`CEDANA_GPU_KEEP_WARM` | `false` | Keeps one process holding the CUDA driver initialized, which takes the driver's first-use cost (seconds on a node with several GPUs) off every restore. The driver's kernel modules can't be unloaded while the daemon runs with this on. |

## plugins

Where plugins come from, and where they are installed.

| Setting | Default | Meaning |
| --- | --- | --- |
| `plugins.bin_dir`<br>`CEDANA_PLUGINS_BIN_DIR` | `/usr/local/bin` | Where the plugins' binaries are |
| `plugins.lib_dir`<br>`CEDANA_PLUGINS_LIB_DIR` | `/usr/local/lib` | Where the plugins' libraries are |
| `plugins.builds`<br>`CEDANA_PLUGINS_BUILDS` | `release` | Which builds to list and install: `release`, or `alpha` for those of branches |
| `plugins.local_search_path`<br>`CEDANA_PLUGINS_LOCAL_SEARCH_PATH` |  | Where to look for plugins built locally: directories, separated by colons |

## slurm

For the nodes of a SLURM cluster, where the installer writes most of it.

| Setting | Default | Meaning |
| --- | --- | --- |
| `slurm.unprivileged`<br>`CEDANA_SLURM_UNPRIVILEGED` | `false` | Runs each job's monitor as the job's user, with only the capabilities `CAP_SYS_PTRACE` and `CAP_CHECKPOINT_RESTORE`. When `false`, the monitor is root and the checkpoint is given to the job's user, so the storage must let root write and change ownership. `cedana-slurm setup` writes it on the SPANK plugin's line in `plugstack.conf`. |
| `slurm.spoke`<br>`CEDANA_SLURM_SPOKE` |  | The gRPC address (`<host>:<port>`) of the cluster's spoke |
| `slurm.spoke_ca`<br>`CEDANA_SLURM_SPOKE_CA` | `/etc/cedana/spoke-ca.crt` | The path of the CA certificate that signed the spoke's. The helper fetches it from the spoke, and trusts it once MUNGE says the spoke's root vouched for it. |
| `slurm.spoke_api_port`<br>`CEDANA_SLURM_SPOKE_API_PORT` | `8090` | The port of the spoke's API (HTTPS, on the same host), which serves its CA |
| `slurm.spoke_door_port`<br>`CEDANA_SLURM_SPOKE_DOOR_PORT` | `8443` | The port the spoke serves the registry, storage, telemetry and declarative restore on (HTTPS, on the same host) |

## k8s

For the nodes of a Kubernetes cluster, where the Helm chart sets it.

| Setting | Default | Meaning |
| --- | --- | --- |
| `k8s.fallback_cold_start`<br>`CEDANA_K8S_FALLBACK_COLD_START` | `true` | Starts a container fresh when its restore fails, instead of failing the pod |
| `k8s.install_deps`<br>`CEDANA_K8S_INSTALL_DEPS` | `true` | Installs the host packages that are missing when the helper sets a node up. When `false`, it changes no packages and only logs them, with the commands that install them. |
| `k8s.spoke`<br>`CEDANA_K8S_SPOKE` |  | The gRPC address (`<host>:<port>`) of the cluster's spoke |
| `k8s.spoke_ca`<br>`CEDANA_K8S_SPOKE_CA` |  | The path of the CA certificate that signed the spoke's, which the spoke publishes in the cluster. The helper connects only to a spoke it can verify with it. |
| `k8s.spoke_door_port`<br>`CEDANA_K8S_SPOKE_DOOR_PORT` | `8443` | The port the spoke serves the registry, storage and telemetry on (HTTPS, on the same host) |

## aws

The login for S3 storage.

| Setting | Default | Meaning |
| --- | --- | --- |
| `aws.credentials_mode`<br>`CEDANA_AWS_CREDENTIALS_MODE`<br>`AWS_CREDENTIALS_MODE` | `static` | `static` (the keys below), `eksPodIdentity` or `ambient` (whatever the AWS default chain finds, such as the machine's role) |
| `aws.access_key_id`<br>`CEDANA_AWS_ACCESS_KEY_ID`<br>`AWS_ACCESS_KEY_ID` |  | The access key's id |
| `aws.secret_access_key`<br>`CEDANA_AWS_SECRET_ACCESS_KEY`<br>`AWS_SECRET_ACCESS_KEY` |  | The access key's secret |
| `aws.region`<br>`CEDANA_AWS_REGION`<br>`AWS_REGION` |  | The bucket's. Empty is the default region. |
| `aws.endpoint`<br>`CEDANA_AWS_ENDPOINT`<br>`AWS_ENDPOINT` |  | The address of other S3-compatible storage. Empty is AWS's. |

## csx

Cedana Storage Express.

| Setting | Default | Meaning |
| --- | --- | --- |
| `csx.sock_addr`<br>`CEDANA_CSX_SOCK_ADDR` | `/run/csx.sock` | The path of the CSX daemon's socket |

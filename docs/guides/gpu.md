# Checkpoint/restore with GPUs

{% hint style="warning" %}
Checkpoint/restore with GPUs is currently only supported for NVIDIA GPUs.
{% endhint %}

## Prerequisites

1. A connection to a spoke, which released plugins come through (see [authentication](../get-started/authentication.md)): on Kubernetes the chart sets it, on SLURM and a single machine the node agent.
2. Install a GPU plugin.

- **Option 1: GPU Plugin**

  The GPU plugin is Cedana's proprietary plugin for high performance GPU checkpoint/restore that supports multi-process and multi-GPU workloads. If unavailable to you, check option 2.

  ```sh
  sudo cedana plugin install gpu
  ```

- **Option 2: CRIU CUDA Plugin**

  The CRIU CUDA plugin (CRIUgpu) is developed by the CRIU community and uses the [NVIDIA CUDA checkpoint utility](https://github.com/NVIDIA/cuda-checkpoint) under the hood.

  ```sh
  sudo cedana plugin install criu/cuda
  ```

3. Ensure the daemon is running, see [installation](../get-started/installation.md).
4. Do a health check to ensure the plugin is ready, see [health checks](../get-started/health.md).

Check out [Cedana vs. CRIU CUDA for GPU Checkpoint/Restore](https://app.gitbook.com/s/2VUqakyWqaX9NCnQNYjD/articles/cedana-vs.-criu-cuda-for-gpu-checkpoint-restore "mention") for a performance comparison between the two plugins.

|                | Driver                                   | Multi-GPU | Multi-process | Arch         |
| -------------- | ---------------------------------------- | --------- | ------------- | ------------ |
| **Cedana GPU** | one that supports CUDA 11.8 through 13.3 | ✅        | ✅            | amd64, arm64 |
| **CRIU CUDA**  | 570 or newer                             | ✅        | ❌            | amd64        |

`nvidia-smi` shows the CUDA version your driver supports. With the Cedana GPU plugin, the health check fails on an older one and warns about a newer one.

## Usage (GPU plugin)

### Single process

{% hint style="info" %}
Cedana GPU checkpoint/restore is only possible for processes/containers started with it, using `cedana run --gpu-enabled` (see [managed process/container](managed.md)): it can't be added to one that is already running. If you don't want the daemon to run it, use `cedana run --no-server --gpu-enabled`, which spawns the process/container as a child of the CLI instead; the daemon can then manage it with `cedana manage --gpu-enabled`.
{% endhint %}

1. You may clone the [cedana-samples repository](https://github.com/cedana/cedana-samples) for some example GPU workloads.
2. Run a process with GPU support:

```sh
cedana run process --attach --gpu-enabled --jid <job_id> -- cedana-samples/gpu_smr/vector_add
```

3. Checkpoint:

```sh
cedana dump job <job_id>
```

4. Restore:

```sh
cedana restore job --attach <job_id>
```

### Multi-process/GPU

Multi-process and multi-GPU workloads, including ones using [NCCL](https://developer.nvidia.com/nccl), need no extra option: dump and restore them as above. A job that spans several nodes is not supported.

## Usage (CRIU CUDA plugin)

### Single process

You can checkpoint/restore normally as you do for CPU workloads. See [checkpoint/restore basics](basics.md).

### Multi-process

This is currently not supported. You should use the Cedana GPU plugin for multi-process workloads.

{% hint style="info" %}
For all available CLI options, see [CLI reference](../references/cli/cedana.md). Directly interacting with daemon is also possible through gRPC, see [API reference](../references/api.md).
{% endhint %}

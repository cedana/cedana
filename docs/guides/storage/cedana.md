# Cedana Storage

Cedana Storage (`cedana://`) keeps checkpoints in Cedana Cloud's object storage, which a node is let into through its cluster's spoke, or with the machine's own login. This is the fastest way to get started with remote checkpoint/restore, as it needs no bucket or credentials of your own.

{% hint style="warning" %}
If you're using Cedana on an Amazon EKS cluster, you'll likely get higher performance using [Amazon S3](s3.md).
{% endhint %}

## Prerequisites

1. An agreement with Cedana that includes `storage` (the Cedana UI's Billing page lists what yours includes). Without it a checkpoint to `cedana://` is refused before the workload is touched, and a daemon asked directly fails as it stores the checkpoint; checkpoints already there can still be restored, listed and deleted.
2. An enrolled Kubernetes or SLURM cluster, or [single machine](../../get-started/installation.md#a-single-machine-as-a-cluster), whose nodes get access through the spoke and need no credential configured; or a machine with `cedana` by itself, once [logged in](../../get-started/authentication.md#cedana-by-itself). The files themselves don't pass through the spoke: for each file (each part, when uploading a large one) Cedana Cloud gives the node a link that works for 15 minutes, and the node uploads or downloads it directly, so nodes need outbound HTTPS to Amazon S3. On SLURM a job is restored as its user, who gets links only to the files of a checkpoint they may restore.
3. Install the **storage/cedana** plugin with `sudo cedana plugin install storage/cedana`, which needs `storage` in the agreement too.
4. Ensure the daemon is running, see [installation](../../get-started/installation.md).
5. Do a health check to ensure the plugin is ready, see [health checks](../../get-started/health.md).

## Checkpoint

To checkpoint to Cedana Storage, simply set the `--dir` to a path that starts with `cedana://<path>`, for example:

```sh
sudo cedana dump ... --dir cedana://path/to/dir
```

For example, as explained in [managed checkpoint/restore](../basics.md#managed-checkpoint-restore), to checkpoint a job to Cedana Storage:

```sh
sudo cedana dump job my-job-1 --dir cedana://my-checkpoints
```

If you do `cedana job checkpoints my-job-1`, you will see the latest checkpoint:

```
ID            TIME                 SIZE     PATH
my-job-1      2025-02-19 12:30:36  -        cedana://my-checkpoints/dump-job.tar
```

## Restore

Similarly, to restore from Cedana Storage, simply set the `--path` to your checkpoint path in Cedana Storage, for example:

```sh
sudo cedana restore ... --path cedana://path/to/dump.tar
```

For example, as explained in [managed checkpoint/restore](../basics.md#managed-checkpoint-restore), to restore a job from Cedana Storage:

```sh
sudo cedana restore job --attach my-job-1
```

This will automatically restore from the latest checkpoint for `my-job-1`, which is stored in Cedana Storage.

## Compression

All compression algorithms supported for basic checkpoint/restore are supported. See [compression](../basics.md#compression) for more information.

{% hint style="info" %}
For better performance when remote checkpointing/restoring large processes/containers, especially when using [checkpoint/restore with GPUs](../gpu.md), always use compression. The `lz4` compression algorithm is a good compromise between speed and compression ratio.
{% endhint %}

## Streaming

High-performance low-overhead streaming of checkpoints is also supported by the `storage/cedana` plugin. Follow instructions on [checkpoint/restore streamer](../streamer.md) to use streaming with this plugin.

## Enable by default

To use Cedana Storage by default, set the `checkpoint.dir` field in the [configuration](../../get-started/configuration.md) to a path that starts with `cedana://`.

## See also

- [Amazon S3](s3.md)
- [Cedana Storage Express](csx.md)

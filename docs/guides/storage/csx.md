# Cedana Storage Express (CSX)

Cedana Storage Express (CSX) is Cedana's NFS-backed storage solution. It uses tmpfs, local disk and NFS to efficiently do checkpoint/restore.
The **storage/csx** plugin lets the Cedana daemon checkpoint and restore through a local CSX daemon.

## Prerequisites

1. An agreement with Cedana that includes `storage`, and a machine that can install plugins: a node of a cluster, or one that is logged in (see [authentication](../../get-started/authentication.md)).
2. Install the **storage/csx** plugin with `sudo cedana plugin install storage/csx`.
3. Install the **csx** binary with `sudo cedana plugin install csx`.
4. Ensure the Cedana daemon is running. See [installation](../../get-started/installation.md).

## Start the CSX daemon

Once the Cedana daemon is running, start the CSX daemon:

```sh
sudo csx
```

The CSX daemon requires root privileges because it creates `tmpfs` mounts. The **storage/csx** plugin connects to its Unix socket, configured by `csx.sock_addr` in the [daemon configuration](../../get-started/configuration.md), so the CSX daemon must remain running while checkpointing or restoring.
Complete documentation for the CSX daemon is work in progress.

## Checkpoint

To checkpoint to CSX, set `--dir` to `csx://`:

```sh
sudo cedana dump ... --dir csx://
```

For example, from a Cedana source checkout, start the included test workload as a managed job:

```sh
sudo cedana exec ./test/workloads/date-loop.sh -j test -a
```

Then checkpoint the job from another terminal:

```sh
sudo cedana dump job test --dir csx://
```

Cedana records the generated checkpoint path in the job metadata with the `csx://` prefix. This prefix ensures that subsequent operations automatically use the **storage/csx** plugin.

## Restore

As explained in [managed checkpoint/restore](../basics.md#managed-checkpoint-restore), a managed job can be restored without specifying its checkpoint path:

```sh
sudo cedana restore job test
```

Cedana reads the latest checkpoint path from the job metadata and automatically restores it through CSX.

To restore an unmanaged checkpoint, pass its recorded CSX path explicitly:

```sh
sudo cedana restore ... --path csx://<dump-path>
```

## Compression

All compression algorithms supported for basic checkpoint/restore are supported. See [compression](../basics.md#compression) for more information.

## Streaming

Checkpoint/restore streaming is not currently supported by the **storage/csx** plugin. Leave `--streams` unset or set it to `0` when using CSX.

## Listing

CSX cannot list the checkpoints it holds, so `cedana` cannot read a `csx://` directory, and a cluster's spoke does not scan it: it knows CSX checkpoints from the checkpoints it took.

## Enable by default

To use CSX without passing `--dir csx://` for every checkpoint, set `CEDANA_CHECKPOINT_DIR=csx://` in the Cedana daemon's environment.

Alternatively, set `checkpoint.dir` in the [daemon configuration](../../get-started/configuration.md):

```json
{
  "checkpoint": {
    "dir": "csx://"
  }
}
```

Restart the Cedana daemon after changing its environment or configuration.

## See also

- [Amazon S3](s3.md)
- [Cedana Storage](cedana.md)

# Checkpoint/restore basics

The Cedana daemon is designed to checkpoint/restore processes as well as containers. It is for root only, so the commands need `sudo`, except [without it](#without-daemon).

## Checkpoint

To checkpoint:

```sh
sudo cedana dump <type> ...
```

Where `<type>` can be `process`, `containerd`, `podman`, `runc`, `crun`, `job`, etc. See [features](../get-started/features.md) for all plugins that support checkpointing.

For example, to checkpoint a process:

```sh
sudo cedana dump process <PID> --dir /tmp
```

A `--dir` flag can be used to specify the _parent_ directory where the checkpoint will be stored. If not provided, the checkpoint will be stored in the default checkpoint directory as specified in the [configuration](../get-started/configuration.md), or in `/tmp` if not set. You may also specify a `--name` flag to give a custom name to the checkpoint file.

{% hint style="info" %}
See [CLI reference](../references/cli/cedana_dump_process.md) for all available options for process checkpoint.
{% endhint %}

## Restore

```sh
sudo cedana restore <type> ...
```

Where `<type>` can be `process`, `containerd`, `podman`, `runc`, `crun`, `job`, etc. See [features](../get-started/features.md) for all plugins that support restoring.

For example, to restore a process:

```sh
sudo cedana restore process --path <path-to-dump>
```

Notice that for restore the flag is called `--path` instead of `--dir` (as in dump), this is because it can be a path to a compressed file, or to a directory if not compressed.

## Without daemon

{% hint style="warning" %}
Not all plugins support this. Please check [features](../get-started/features.md) for details.
{% endhint %}

With `--no-server`, the command does the work itself, as the user who runs it:

```sh
cedana run process --no-server -- <command>
cedana dump process <PID> --no-server
cedana restore process --path <path-to-dump> --no-server
```

It needs no `sudo` for a process that is all your own, with [GPU support](gpu.md) or not (see [security](security.md#users-who-are-not-root)). What it runs or restores is a child of the command, which goes on until that exits. So you can also restore a shell process, for example, and interact with it directly.

{% hint style="info" %}
See [CLI reference](../references/cli/cedana_restore_process.md) for all available options for process restore.
{% endhint %}

## Managed checkpoint/restore

As explained in [managed process/container](managed.md), a job can be of any type, and thus can be checkpointed and restored using the `cedana dump job` and `cedana restore job` subcommands.

The `cedana dump/restore job` subcommands have the same options as their non-managed counterparts, but with pretty good defaults. For e.g., the `--path` flag is not required for `cedana restore job`, as the checkpoint path is stored in the job metadata.

If you do `cedana job list` after checkpointing a job, you will see the latest checkpoint time and size:

```
JOB             TYPE       PID  STATUS  GPU  CHECKPOINT     SIZE     LOG
famous_hopper7  process  32675  halted  no   3 seconds ago  610 KiB
```

To view all checkpoints for a job, use `cedana job checkpoints <job_id>`:

```
ID                                    TIME                 SIZE     PATH
141d52b4-0d1f-4911-a0da-abfab3358d16  2025-02-19 12:32:01  586 KiB  /tmp/dump-process-famous_hopper7-1739986321.tar
386dcce4-a29d-4acb-ab03-12d41b7c42ce  2025-02-19 12:30:36  610 KiB  /tmp/dump-process-famous_hopper7-1739986236.tar
```

## Compression

The `cedana dump` subcommand supports a `--compression` flag to specify the compression algorithm to use. For example:

```sh
sudo cedana dump process <PID> --dir /tmp --name xyz --compression gzip
```

This will create a compressed checkpoint file with the path `/tmp/xyz.tar.gz`. The `--name` flag is optional, and if not provided, the daemon will choose a unique name based on some metadata.

When restoring, the daemon will automatically detect the compression algorithm used and decompress the file. Simply provide the path to the compressed file. Beside each checkpoint is its manifest, `<checkpoint>.manifest.json`, which a restore needs: move or copy the two together. It names what the checkpoint is made of, by component (`cedana`, `criu`, and `gpu` or `streamer` when they were used), each with its release and format, and which of Cedana's plugins a restore needs.

```sh
sudo cedana restore process --path /tmp/xyz.tar.gz
```

Supported values for `--compression` are `none`, `tar`, `gzip`, `lz4`, `zlib`.

{% hint style="info" %}
The default is `none`, which leaves a local checkpoint as a directory and stores a remote one as a `.tar`. You may also specify the default compression algorithm in the [configuration](../get-started/configuration.md).
{% endhint %}

## Remote storage

Cedana supports checkpointing/restoring to/from remote storage, through storage plugins. Check out the following guides for specific remote storage:

- [Amazon S3](storage/s3.md)
- [Cedana Storage](storage/cedana.md)
- [Cedana Storage Express](storage/csx.md)

## Advanced

- [Checkpoint/restore with GPUs](gpu.md)
- [Checkpoint/restore runc](runc.md)
- [Checkpoint/restore crun](crun.md)
- [Checkpoint/restore containerd](containerd.md)
- [Checkpoint/restore podman](podman.md)
- [Checkpoint/restore streamer](streamer.md)
- [Checkpoint/restore kubernetes](kubernetes.md)

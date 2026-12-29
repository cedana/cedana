# Managed process/container

The Cedana daemon is designed to manage the entire lifecycle of a process/container, including checkpoint/restore, in the larger Cedana system.

Managed processes/containers are those that are spawned using `cedana run` ([CLI reference](../references/cli/cedana_run.md)). This command creates a managed job, which can be checkpointed and restored using `cedana dump job` and `cedana restore job` subcommands.

<figure><img src="../.gitbook/assets/image.png" alt=""><figcaption></figcaption></figure>

By default, jobs are stored in a local DB (`/tmp/cedana.db`), which many systems empty when they reboot. Set `db.path` in [configuration](../get-started/configuration.md) to keep it elsewhere.

The daemon is for root only, so all of these commands need `sudo`. For a process of your own without it, see [without daemon](basics.md#without-daemon).

## Create a new job

To run a new managed job:

```sh
sudo cedana run <type> ...
```

Where `<type>` can be `process`, `containerd`, `podman`, `runc`, `crun`, etc. See [features](../get-started/features.md) for all plugins that support running managed jobs.

For example, to run a new managed process:

```sh
sudo cedana run process --jid <job_id> -- echo "Hello, world!"
```

The `--jid` flag is optional, and if not provided, a random job ID will be generated.

## Manage an existing job

It's also possible to start managing an existing process/container:

```sh
sudo cedana manage <type> ...
```

Where `<type>` can be `process`, `containerd`, `podman`, `runc`, `crun`, etc. See [features](../get-started/features.md) for all plugins that support managing existing jobs.

For example, to manage an existing process:

```sh
sudo cedana manage process <PID> [args...]
```

## Manage an upcoming job

It's also possible to start managing an upcoming process/container:

```sh
sudo cedana manage --upcoming <type> ...
```

Where `<type>` can be `process`, `containerd`, `podman`, `runc`, `crun`, etc. See [features](../get-started/features.md) for all plugins that support managing upcoming jobs. The manage command will block and wait for the process/container to become available.

For example, to manage an upcoming runc container:

```sh
sudo cedana manage --upcoming runc <container-id> [args...]
```

## List managed jobs

The subcommand `cedana job` has many subcommands such as `list`, `kill`, `delete`, etc. Check the [CLI reference](../references/cli/cedana_job.md) for all available subcommands.

```sh
sudo cedana job list
```

```
JOB             TYPE      PID  STATUS  GPU  CHECKPOINT  SIZE  LOG
used_gould8     process  5336  halted  yes                    /var/log/cedana-output-used_gould8.log
clean_davinci7  runc     3680  halted  no
easy_tu9        process  3892  halted  yes
```

`cedana ps` is a shorthand for `cedana job list`.

## Attach I/O

To attach to the I/O of a job, use the `--attach` flag:

```sh
sudo cedana run <type> --attach ...
```

This will attach the standard input, output, and error streams to the terminal, including the job's exit status. Press `Ctrl+C` to detach, and the job will continue running in the background.

If you list the jobs, you will see that the job is attachable:

```
JOB             TYPE      PID  STATUS  GPU  CHECKPOINT  SIZE  LOG
clean_davinci7  runc     3680  halted  no                     [Attachable]
```

To attach to the job again, use the `cedana job attach` subcommand:

```sh
sudo cedana job attach <job_id>
```

Or the generic `cedana attach` if you want to attach using the job's PID:

```sh
sudo cedana attach <PID>
```

If you want to make a job attachable, but not attach to it immediately, you can use the `--attachable` flag:

```sh
sudo cedana run <type> --attachable ...
```

## View job logs

By default, the jobs stdout/stderr are stored in the `/var/log/` directory. If you do `cedana job list`, you will see the path to the log file.

```
JOB             TYPE      PID  STATUS  GPU  CHECKPOINT  SIZE  LOG
used_gould8     process  5336  halted  yes                    /var/log/cedana-output-used_gould8.log
```

You can also pass a custom log path. See [CLI reference](../references/cli/cedana_run.md) for `cedana run` subcommand.

If the job has attachable I/O, it will appear as such:

```
JOB             TYPE      PID  STATUS  GPU  CHECKPOINT  SIZE  LOG
used_gould8     process  5336  halted  yes                    [Attachable]
```

## Checkpoint/restore

Once the daemon has started managing a job, it can be checkpointed and restored using the `cedana dump job` and `cedana restore job` subcommands. See [managed checkpoint/restore basics](basics.md#managed-checkpoint-restore) for more information.

## Checkpoint/restore with GPUs

GPU C/R support is also available for managed jobs. Check out the [checkpoint/restore with GPUs](gpu.md) guide for more information.

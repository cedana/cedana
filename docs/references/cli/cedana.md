## cedana

Root command for Cedana

### Synopsis


 ________  _______   ________  ________  ________   ________
|\   ____\|\  ___ \ |\   ___ \|\   __  \|\   ___  \|\   __  \
\ \  \___|\ \   __/|\ \  \_|\ \ \  \|\  \ \  \\ \  \ \  \|\  \
 \ \  \    \ \  \_|/_\ \  \ \\ \ \   __  \ \  \\ \  \ \   __  \
  \ \  \____\ \  \_|\ \ \  \_\\ \ \  \ \  \ \  \\ \  \ \  \ \  \
   \ \_______\ \_______\ \_______\ \__\ \__\ \__\\ \__\ \__\ \__\
    \|_______|\|_______|\|_______|\|__|\|__|\|__| \|__|\|__|\|__|

    
Checkpoint, migrate and restore processes, containers and GPUs.
Property of Cedana, Corp.


### Options

```
      --address string          address to use (host:port for TCP, path for UNIX, cid:port for VSOCK)
      --config string           one-time config JSON string (merge with existing config)
      --config-dir string       custom config directory
  -h, --help                    help for cedana
      --init-config             initialize config file with defaults and env var overrides
      --merge-config            same as --init-config but does not overwrite existing config file, only merges new values into it
      --profiling               enable profiling/show profiling data
      --profiling-path string   path to write profiling JSON to
      --protocol string         protocol to use (TCP, UNIX, VSOCK)
```

### SEE ALSO

* [cedana attach](cedana_attach.md)	 - Attach stdin/out/err to a process/container
* [cedana check](cedana_check.md)	 - Health check
* [cedana checkpoint](cedana_checkpoint.md)	 - Manage job checkpoints (alias of `job checkpoint`)
* [cedana checkpoints](cedana_checkpoints.md)	 - List all checkpoints for a job (alias of `checkpoint list <JID>`)
* [cedana completion](cedana_completion.md)	 - Generate the autocompletion script for the specified shell
* [cedana daemon](cedana_daemon.md)	 - Manage the daemon
* [cedana delete](cedana_delete.md)	 - Delete a managed process/container (job) (alias of `job delete <JID>...`)
* [cedana dump](cedana_dump.md)	 - Dump a container/process
* [cedana dump-vm](cedana_dump-vm.md)	 - Dump a VM
* [cedana exec](cedana_exec.md)	 - Run a managed process (job) (alias of `run process <path> [args...]`)
* [cedana features](cedana_features.md)	 - Show feature matrix of plugins (alias of `plugin features [plugin]...`)
* [cedana freeze](cedana_freeze.md)	 - Freeze a container/process
* [cedana job](cedana_job.md)	 - Manage jobs
* [cedana jobs](cedana_jobs.md)	 - List all managed processes/containers (jobs) (alias of `job list`)
* [cedana k8s](cedana_k8s.md)	 - Helper for setting up and running in Kubernetes
* [cedana kill](cedana_kill.md)	 - Kill a managed process/container (job) (alias of `job kill <JID>...`)
* [cedana login](cedana_login.md)	 - Log this machine in to Cedana, to install plugins and use Cedana Storage
* [cedana logout](cedana_logout.md)	 - Log this machine out of Cedana, and remove its access key
* [cedana machine](cedana_machine.md)	 - Use this machine as a cluster of one node, with its own spoke
* [cedana manage](cedana_manage.md)	 - Manage an existing/upcoming process/container (create a job)
* [cedana plugin](cedana_plugin.md)	 - Manage plugins
* [cedana plugins](cedana_plugins.md)	 - List plugins (specify plugin <name>@<version> to filter) (alias of `plugin list [plugin]...`)
* [cedana ps](cedana_ps.md)	 - List all managed processes/containers (jobs) (alias of `job list`)
* [cedana query](cedana_query.md)	 - Query containers/processes
* [cedana restore](cedana_restore.md)	 - Restore a container/process
* [cedana run](cedana_run.md)	 - Run a managed process/container (create a job)
* [cedana slurm](cedana_slurm.md)	 - Helper for setting up and running in Slurm
* [cedana unfreeze](cedana_unfreeze.md)	 - Unfreeze a container/process
* [cedana version](cedana_version.md)	 - Print the version of Cedana


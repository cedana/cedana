## cedana restore job

Restore a managed process/container (job)

```
cedana restore job <JID> [flags]
```

### Options

```
      --address string                (containerd) containerd socket address
  -b, --bundle string                 (crun) bundle
      --console-socket string         (crun) path to an AF_UNIX socket which will receive a file descriptor referencing the master end of the console's pseudoterminal
  -d, --detach                        (crun) detach from the container's process, ignored if not using --no-server and is always true
      --env strings                   (containerd) list of additional environment variables
      --gpus int32Slice               (containerd) add GPUs to the container (e.g. 0,1,2) (default [])
  -h, --help                          help for job
      --id string                     (containerd) new id
      --image string                  (containerd) image to use
      --log string                    (crun) log file to write logs to if --no-server
      --log-format string             (crun) log format to use if --no-server (json, text) (default "text")
      --namespace string              (containerd) containerd namespace
      --netns-eth0-ipv4-addr string   (crun) new IPv4 address for eth0 in the restored container
      --no-new-keyring                (crun) do not create a new session keyring.
      --no-pivot                      (containerd) disable use of pivot-root
      --no-subreaper                  (crun) disable the use of the subreaper used to reap reparented processes
      --root string                   (crun) root
      --rootless string               (crun) ignore cgroup permission errors (true, false, auto) (default "auto")
      --systemd-cgroup                (crun) enable systemd cgroup support, expects cgroupsPath to be of form 'slice:prefix:name' for e.g. 'system.slice:runc:434234'
```

### Options inherited from parent commands

```
  -a, --attach                  attach stdin/out/err
      --attachable              make it attachable, but don't attach
      --checksum string         expected GPU state checksum from the dump; a mismatch fails a strict restore
      --checksum-file string    write the GPU state checksum read by the restore to this file
      --config string           one-time config JSON string (merge with existing config)
      --config-dir string       custom config directory
      --criu-opts string        CRIU options JSON (overrides individual CRIU flags)
      --error-file string       with --no-server, write why the restore failed to this file
      --external strings        resources from external namespaces (can be multiple)
      --file-locks              restore file locks
      --gpu-id string           specify existing GPU controller ID to attach (internal use only)
      --init-config             initialize config file with defaults and env var overrides
      --leave-stopped           leave the process stopped after restore
      --link-remap              remap links to invisible files during restore
      --merge-config            same as --init-config but does not overwrite existing config file, only merges new values into it
      --no-server               run without server
  -o, --out string              log path to forward stdout/err
  -p, --path string             path of dump
      --pid-file string         file to write PID to
      --profiling               enable profiling/show profiling data
      --profiling-path string   path to write profiling JSON to
      --protocol string         protocol to use (TCP, UNIX, VSOCK)
      --result-file string      with --no-server, write the restore result (RestoreResp) as JSON to this file once restored, before the restored process exits
      --shell-job               process is not session leader (shell job)
      --tcp-close               allow listening TCP sockets to exist on restore
      --tcp-established         restore tcp established connections
```

### SEE ALSO

* [cedana restore](cedana_restore.md)	 - Restore a container/process


## cedana restore

Restore a container/process

### Options

```
  -a, --attach                 attach stdin/out/err
      --attachable             make it attachable, but don't attach
      --checksum string        expected GPU state checksum from the dump; a mismatch fails a strict restore
      --checksum-file string   write the GPU state checksum read by the restore to this file
      --criu-opts string       CRIU options JSON (overrides individual CRIU flags)
      --error-file string      with --no-server, write why the restore failed to this file
      --external strings       resources from external namespaces (can be multiple)
      --file-locks             restore file locks
      --gpu-id string          specify existing GPU controller ID to attach (internal use only)
  -h, --help                   help for restore
      --leave-stopped          leave the process stopped after restore
      --link-remap             remap links to invisible files during restore
      --no-server              run without server
  -o, --out string             log path to forward stdout/err
  -p, --path string            path of dump
      --pid-file string        file to write PID to
      --result-file string     with --no-server, write the restore result (RestoreResp) as JSON to this file once restored, before the restored process exits
      --shell-job              process is not session leader (shell job)
      --tcp-close              allow listening TCP sockets to exist on restore
      --tcp-established        restore tcp established connections
```

### Options inherited from parent commands

```
      --address string          address to use (host:port for TCP, path for UNIX, cid:port for VSOCK)
      --config string           one-time config JSON string (merge with existing config)
      --config-dir string       custom config directory
      --init-config             initialize config file with defaults and env var overrides
      --merge-config            same as --init-config but does not overwrite existing config file, only merges new values into it
      --profiling               enable profiling/show profiling data
      --profiling-path string   path to write profiling JSON to
      --protocol string         protocol to use (TCP, UNIX, VSOCK)
```

### SEE ALSO

* [cedana](cedana.md)	 - Root command for Cedana
* [cedana restore containerd](cedana_restore_containerd.md)	 - Restore a containerd container
* [cedana restore crun](cedana_restore_crun.md)	 - Restore a crun container
* [cedana restore job](cedana_restore_job.md)	 - Restore a managed process/container (job)
* [cedana restore podman](cedana_restore_podman.md)	 - Restore a podman container
* [cedana restore process](cedana_restore_process.md)	 - Restore a process
* [cedana restore runc](cedana_restore_runc.md)	 - Restore a runc container


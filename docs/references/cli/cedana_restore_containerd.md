## cedana restore containerd

Restore a containerd container

```
cedana restore containerd [container-id] [args...] [flags]
```

### Options

```
      --address string     containerd socket address
      --env strings        list of additional environment variables
      --gpus int32Slice    add GPUs to the container (e.g. 0,1,2) (default [])
  -h, --help               help for containerd
      --id string          new id
      --image string       image to use
      --namespace string   containerd namespace
      --no-pivot           disable use of pivot-root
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


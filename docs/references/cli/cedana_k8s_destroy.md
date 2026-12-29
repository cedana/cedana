## cedana k8s destroy

Destroy and cleanup cedana on host

```
cedana k8s destroy [flags]
```

### Options

```
  -h, --help   help for destroy
```

### Options inherited from parent commands

```
      --address string          address to use (a path for unix, cid:port for vsock)
      --config string           one-time config JSON string (merge with existing config)
      --config-dir string       custom config directory
      --init-config             initialize config file with defaults and env var overrides
      --merge-config            same as --init-config but does not overwrite existing config file, only merges new values into it
      --profiling               enable profiling/show profiling data
      --profiling-path string   path to write profiling JSON to
      --protocol string         protocol to use (unix, vsock)
```

### SEE ALSO

* [cedana k8s](cedana_k8s.md)	 - Helper for setting up and running in Kubernetes


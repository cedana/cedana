## cedana checkpoint verify

Verify a checkpoint directory against the trusted keys (checkpoint.trusted_keys)

```
cedana checkpoint verify <dir> [flags]
```

### Options

```
  -h, --help   help for verify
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

* [cedana checkpoint](cedana_checkpoint.md)	 - Manage job checkpoints (alias of `job checkpoint`)


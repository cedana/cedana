## cedana checkpoint

Manage job checkpoints (alias of `job checkpoint`)

### Synopsis

 (alias of `job checkpoint`)

### Options

```
  -h, --help   help for checkpoint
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
* [cedana checkpoint inspect](cedana_job_checkpoint_inspect.md)	 - Inspect a checkpoint
* [cedana checkpoint keygen](cedana_checkpoint_keygen.md)	 - Generate a checkpoint signing key at <path>, and its public key at <path>.pub
* [cedana checkpoint list](cedana_job_checkpoint_list.md)	 - List all checkpoints for a job
* [cedana checkpoint verify](cedana_checkpoint_verify.md)	 - Verify a checkpoint directory against the trusted keys (checkpoint.trusted_keys)


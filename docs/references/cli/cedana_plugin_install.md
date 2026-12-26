## cedana plugin install

Install a plugin (specify version with <plugin>@<version>)

```
cedana plugin install <plugin>... [flags]
```

### Options

```
      --exact   Fail for a plugin that can't be brought to the version asked for, rather than keep the installed one
  -h, --help    help for install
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

* [cedana plugin](cedana_plugin.md)	 - Manage plugins


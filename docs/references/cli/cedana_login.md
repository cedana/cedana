## cedana login

Log this machine in to Cedana, to install plugins (reads the token from stdin if not given)

### Synopsis

Log this machine in to Cedana with a token from the Cedana UI ("Add a cluster or machine"). It may then install the plugins your organization's agreement includes. Once is enough: the login is kept in the config. The nodes of a cluster need none.

```
cedana login [token] [flags]
```

### Options

```
  -h, --help   help for login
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


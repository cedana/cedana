## cedana login

Log this machine in to Cedana, to install plugins and use Cedana Storage

### Synopsis

Log this machine in to Cedana, to install the plugins that your organization's agreement includes and to use Cedana Storage (cedana://). It shows a page of your organization's Cedana UI, where someone approves the login. The machine then has an access key of its own, kept as access_key in the config, until it is logged out or the key is removed in the UI.

Where nobody can approve it, create an access key for a machine in the UI and pass it with --with-key, or set CEDANA_ACCESS_KEY, which needs no login. The nodes of a cluster need neither.

```
cedana login [address of the Cedana UI] [flags]
```

### Examples

```
  sudo cedana login acme.cedana.ai
  sudo cedana login --with-key < key.txt
```

### Options

```
  -h, --help       help for login
      --with-key   read an access key from standard input, instead of asking someone to approve the login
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


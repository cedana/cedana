## cedana machine

Use this machine as a cluster of one node, with its own spoke

### Options

```
  -h, --help                    help for machine
      --session-socket string   the spoke's Unix socket, on which a user signs in (default "/run/cedana/spoke.sock")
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
* [cedana machine helper](cedana_machine_helper.md)	 - Connect this machine to its spoke, and checkpoint the daemon's jobs it asks for
* [cedana machine session](cedana_machine_session.md)	 - Print a 12-hour session for the spoke, as you: to sign in to its UI or call its API
* [cedana machine setup](cedana_machine_setup.md)	 - Install the daemon's dependencies and start it as a service, for the machine's spoke


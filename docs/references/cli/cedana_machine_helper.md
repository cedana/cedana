## cedana machine helper

Connect this machine to its spoke, and checkpoint the daemon's jobs it asks for

```
cedana machine helper [flags]
```

### Options

```
      --door string         address the spoke's door is served on to the daemon (default "127.0.0.1:7373")
  -h, --help                help for helper
      --node string         this machine's name (default: its host name, as the spoke has it)
      --spoke string        the spoke's gRPC address (default "localhost:8091")
      --spoke-ca string     the CA certificate the spoke's is signed by, in the spoke's data directory (default "/var/lib/cedana-spoke/ca.crt")
      --spoke-door string   the spoke's door to Cedana Cloud and its telemetry (default "localhost:8443")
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
      --session-socket string   the spoke's Unix socket, on which a user signs in (default "/run/cedana/spoke.sock")
```

### SEE ALSO

* [cedana machine](cedana_machine.md)	 - Use this machine as a cluster of one node, with its own spoke


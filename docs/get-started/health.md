## Health checks

Cedana can be health checked to ensure it fully supports the system and is ready to accept requests.

### Basic

To do a simple health check, ensure the daemon is running, and then run:

```sh
sudo cedana daemon check
```

This checks for basic checkpoint/restore capabilities on the host, and that every installed plugin loads. A plugin loads only into the build of Cedana it was built with. If one doesn't load, the check fails and names it: install it again with `cedana plugin install`, or remove it with `cedana plugin remove`. In a cluster, the node's page in the Cedana UI shows the complete check, run every few minutes, and a node with an error isn't ready.

### Complete

To do a more complete health check, ensure the daemon is running, and then run:

```sh
sudo cedana daemon check --full
```

This health checks all the installed plugins, including some optional checks. If you have installed plugins, you should see an output similar to:

```
CRIU
version                40100                                     ✔
features               available                                 ✔

GPU
status                 available                                 ✔
version                                                          ✔
device count           1                                         ✔
driver API             12040                                     ✔

STREAMER
version                v0.0.6                                    ✔
criu                   supported                                 ✔
pipe pages soft limit  16 KiB                                    •  For optimal performance, `echo 0 >
                                                                    /proc/sys/fs/pipe-user-pages-soft`
pipe pages hard limit  unlimited                                 ✔
pipe max size          1 MiB                                     •  For optimal performance, `echo 4194304 >
                                                                    /proc/sys/fs/pipe-max-size`

RUNC
version                v0.9.239-1-g9acef6f                       ✔
runc binary            available                                 ✔
runc version           1.2.4                                     ✔
runc spec              1.2.0                                     ✔
runc libseccomp        2.5.5                                     ✔

CONTAINERD
version                v0.9.239-1-g9acef6f                       ✔
containerd version     v2.0.1                                    ✔
containerd revision    88aa2f531d6c2922003cc7929e51daf1c14caa0a  ✔
containerd runtime     io.containerd.runc.v2                     ✔

Looks good, with 2 warning(s).

```

Both checks end with `COMPATIBILITY`: the components installed on the machine that are released on their own (`cedana`, `criu`, `gpu`, `streamer`...), with the checkpoint format of each that writes part of a checkpoint. Cedana's own plugins (`runc`, `containerd`, `storage/s3`...) are released with it, so they are listed under `cedana` and share its format. A restore is refused when the checkpoint's formats or CPU architecture don't fit the machine, or when it needs a plugin the machine lacks.

On a node without an NVIDIA GPU, the GPU check passes with the status `no NVIDIA GPU on this node`: the Kubernetes helper installs the GPU plugin on every node.

### Without daemon

You can also run the health check directly, without the daemon:

```sh
sudo cedana check --full
```

Warnings are shown in yellow and are usually related to system configuration or performance. They are not critical but may affect the performance of Cedana.

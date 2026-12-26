## Kubernetes Helper Plugin

Helper commands the Cedana chart's helper DaemonSet runs on each node.

### `cedana k8s setup`

Sets up the node to run Cedana (prerequisites, binaries, plugins, containerd and kubelet configuration, the service), then stays up: it serves the spoke's door on the node and keeps the node connected to its cluster's spoke.

Cedana's binary is the helper image's, and the plugins are at the chart's versions, from the registry through the spoke or from the chart's plugins image. They change only with the chart: a cluster is upgraded whole. When they do, setup fails if one can't be brought to its version, rather than leave another release's in place; a helper that only starts again goes on with the plugins it has while the registry is away. A plugin the organization isn't entitled to (`gpu`) is left out, with a notice in the helper's log, and a later install adds it.

### `cedana k8s destroy`

Removes Cedana from the node: stops the daemon, deletes its config, binaries, plugins and logs, and takes the cedana runtime out of containerd's config (restarting containerd, or k3s/RKE2, if it was there). The chart's uninstaller runs it on each node. While pods of the `cedana` RuntimeClass still run there, a script that only runs `runc` stays in place of `cedana-oci-runtime`, without which they could not be deleted.

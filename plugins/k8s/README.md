## Kubernetes Helper Plugin

Helper commands the Cedana chart's helper DaemonSet runs on each node.

### `cedana k8s setup`

Sets up the node to run Cedana (prerequisites, binaries, plugins, containerd and kubelet configuration, the service), then stays up: it serves the spoke's door on the node and keeps the node connected to its cluster's spoke.

### `cedana k8s destroy`

Cleans up the node after Cedana is stopped.

Not needed if running a Cedana AMI.

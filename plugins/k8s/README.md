## Kubernetes Helper Plugin

Helper commands the Cedana chart's helper DaemonSet runs on each node.

### `cedana k8s setup`

Sets up the node to run Cedana (prerequisites, binaries, plugins, containerd and kubelet configuration, the service), then stays up: it serves the spoke's door on the node and keeps the node connected to its cluster's spoke.

Binaries and plugins are the release the install names (the helper image's cedana and plugins, at the chart's plugin versions) until an admin picks another in the cluster. The spoke then gives the node that release once no Cedana workload runs on it: the helper fetches its `cedana`, checked against the registry's checksum, and installs every plugin at the release's versions from the registry, through the spoke (a plugin the chart turned off stays off), then restarts the daemon on them. A plugin the organization isn't entitled to (`gpu`) is left out, with a notice in the helper's log, and a later install or upgrade adds it. If the rest fails the helper puts back the release the node ran. The release is kept in `/var/lib/cedana/release.json` on the node, so a restarted helper installs it again rather than the image's.

### `cedana k8s destroy`

Removes Cedana from the node: stops the daemon, deletes its config, binaries, plugins and logs, and takes the cedana runtime out of containerd's config (restarting containerd, or k3s/RKE2, if it was there). The chart's uninstaller runs it on each node.

## Authentication

Nodes never hold a Cedana credential. A cluster has one, and its nodes reach Cedana only through the cluster's spoke: it serves them plugins and keeps their telemetry. For [Cedana Storage](../guides/storage/cedana.md) it gets them short-lived links, with which nodes upload and download checkpoints directly.

#### Kubernetes

1. In the Cedana UI, create an enrollment token for the cluster.
2. Install the [Helm chart](https://github.com/cedana/cedana-helm-charts) with it as `spoke.enrollment.token`. It is the chart's only secret: the spoke enrolls the cluster with it, and the cluster pulls Cedana's images with it.

Who may do what in the cluster is decided by Kubernetes RBAC on the API group `cedana.ai`. The chart adds three roles, `cedana-viewer`, `cedana-editor` and `cedana-admin`, which fold into Kubernetes' own `view`, `edit` and `admin`. No Cedana account is needed to use a cluster from inside it.

#### Hosted

People in your organization sign in to your Cedana UI with the account Cedana created for them. Every signed-in person is an admin of the organization's clusters that allow remote control.

#### A single machine

A machine installed with an enrollment token (see [installation](installation.md#a-single-machine-as-a-cluster)) is a cluster of one node: it runs its own spoke, which enrolls it, and the daemon reaches Cedana through it.

Who you are on the machine is your Unix user. `cedana machine session` asks the spoke, on its Unix socket `/run/cedana/spoke.sock`, for a session as the user the kernel says you are, and prints it: sign in to the UI with it, or send it as the bearer token to the spoke's API. It lasts 12 hours. root and the members of the groups `sudo` and `wheel` (the spoke's `--admin-groups`) are `cedana-admin`; everyone else may checkpoint, restore and set policies for their own jobs, and see the rest. No Cedana account is needed.

The daemon on its own, without a spoke, needs no account. Plugins from the online registry, Cedana Storage and telemetry need a connection to a spoke, which is set in the [configuration](configuration.md) as the connection URL and token; on Kubernetes the chart sets it, and on a single machine its node agent.

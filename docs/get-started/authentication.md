## Authentication

Nodes never hold a Cedana credential. A cluster has one, and its nodes reach Cedana (plugins, Cedana Storage, telemetry) only through the cluster's spoke.

#### Kubernetes

1. In the Cedana UI, create an enrollment token for the cluster.
2. Install the [Helm chart](https://github.com/cedana/cedana-helm-charts) with it as `spoke.enrollment.token`. It is the chart's only secret: the spoke enrolls the cluster with it, and the cluster pulls Cedana's images with it.

Who may do what in the cluster is decided by Kubernetes RBAC on the API group `cedana.ai`. The chart adds three roles, `cedana-viewer`, `cedana-editor` and `cedana-admin`, which fold into Kubernetes' own `view`, `edit` and `admin`. No Cedana account is needed to use a cluster from inside it.

#### Hosted

People in your organization sign in to your Cedana UI with the account Cedana created for them. Every signed-in person is an admin of the organization's clusters that allow remote control.

#### A single machine

The daemon on its own needs no account. Plugins from the online registry, Cedana Storage and telemetry need a connection to a spoke, which is set in the [configuration](configuration.md) as the connection URL and token; on Kubernetes the chart sets it.

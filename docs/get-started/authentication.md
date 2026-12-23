## Authentication

A cluster has one Cedana credential, and its spoke holds it. The daemon on each node reaches Cedana through the spoke, which serves it plugins and keeps its telemetry. Two things go directly between a node and Cedana: a Kubernetes node pulls Cedana's images from `registry.cedana.ai`, and with [Cedana Storage](../guides/storage/cedana.md) a node uploads and downloads checkpoints over short-lived links the spoke gets it.

#### Kubernetes

1. In the Cedana UI, create an enrollment token for the cluster.
2. Install the [Helm chart](https://github.com/cedana/cedana-helm-charts) with it as `enrollment.token`. It is the chart's only secret: the spoke enrolls the cluster with it, and the cluster pulls Cedana's images with it.

Who may do what in the cluster is decided by Kubernetes RBAC on the API group `cedana.ai`. The chart adds three roles, `cedana-viewer`, `cedana-editor` and `cedana-admin`, which fold into Kubernetes' own `view`, `edit` and `admin`. No Cedana account is needed to use a cluster from inside it.

#### Hosted

People in your organization sign in to your Cedana UI. Cedana creates the first person's account, and an admin invites the others in Settings. Every signed-in person is an admin of the organization's clusters, except those installed with remote control off. In the cluster they are the user `cedana:<email>` in the group `cedana:admins`, which the chart gives the role `enrollment.hostedRole` names: `admin` unless you lower it to `editor`, `viewer`, or `none` to bind the group or single people yourself.

#### SLURM

Who you are is your Unix user, which MUNGE proves, and SLURM's rules decide what you may do: you act on your own jobs, an account's coordinators administer the account, and SLURM's operators and administrators administer the cluster.

#### A single machine

A machine installed with an enrollment token (see [installation](installation.md#a-single-machine-as-a-cluster)) is a cluster of one node: it runs its own spoke, which enrolls it, and the daemon reaches Cedana through it.

Who you are on the machine is your Unix user. `cedana machine session` asks the spoke, on its Unix socket `/run/cedana/spoke.sock`, for a session as the user the kernel says you are, and prints it: sign in to the UI with it, or send it as the bearer token to the spoke's API, `http://localhost:3000/v1` on the machine. It lasts 12 hours. root and the members of the groups `sudo` and `wheel` (the spoke's `--admin-groups`) are `cedana-admin`; everyone else may checkpoint, restore and set policies for their own jobs, and see the rest. No Cedana account is needed. These rules are the spoke's. The daemon's own socket, which the `cedana` command uses, is root's alone, since the daemon runs, checkpoints and restores as any user: use `sudo cedana`, or the UI and the API as yourself (see [security](../guides/security.md)).

#### The daemon on its own

The daemon needs no account and no spoke to checkpoint and restore. Plugins from the online registry, Cedana Storage and telemetry do need a spoke. There is nothing to set for it, no URL and no token: on a node of a cluster, the Cedana helper opens the socket `/run/cedana/door.sock`, and the daemon reaches the spoke through that. Only root can open it, so use `sudo` for the `cedana plugin` commands that reach the registry.

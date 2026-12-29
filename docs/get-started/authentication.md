## Authentication

`cedana` runs either as part of a cluster, or [by itself](#cedana-by-itself) on a machine. A cluster has one Cedana credential, and its spoke holds it. The daemon on each node reaches Cedana through the spoke, which serves it plugins and keeps its telemetry. Two things go directly between a node and Cedana: a Kubernetes node pulls Cedana's images from `cloud.cedana.ai`, and with [Cedana Storage](../guides/storage/cedana.md) a node uploads and downloads checkpoints over short-lived links the spoke gets it.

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

Who you are on the machine is your Unix user. `cedana machine session` asks the spoke, on its Unix socket `/run/cedana/spoke.sock`, for a session as the user the kernel says you are, and prints it: sign in to the UI with it, or send it as the bearer token to the spoke's API, `http://localhost:3000/v1` on the machine. It lasts 12 hours. root and the members of the groups `sudo` and `wheel` (the spoke's `--admin-groups`) are `cedana-admin`; everyone else may checkpoint, restore and set policies for their own jobs, and see the rest. A container is root's, whichever user it runs as inside. No Cedana account is needed. These rules are the spoke's. The daemon, which the `cedana` command uses, is for root only: use `sudo cedana`, the UI and the API as yourself, or `--no-server` for a process of your own (see [security](../guides/security.md#users-who-are-not-root)).

#### Cedana by itself

`cedana` needs no account to checkpoint and restore. To install plugins from the online registry, or to use [Cedana Storage](../guides/storage/cedana.md), log the machine in, with the address of your organization's Cedana UI:

```sh
sudo cedana login acme.cedana.ai
```

It shows a link and a code. Open the link on any device, sign in, check that the code is the same, and approve it. The machine then has an **access key** of its own. The key is all that is kept, in `/etc/cedana/login.json`, which only root can read, so use `sudo` for the `cedana plugin` commands. It works for as long as the machine uses it, and ends after 90 days without use.

`sudo cedana logout` removes it. So does removing it in the UI, in Settings under **Access keys**. The machine keeps the plugins it has.

Where nobody can approve a login, such as in CI or an image build, create an access key for a machine in the UI. Pass it as the environment variable `CEDANA_ACCESS_KEY`, which needs no login, or keep it on the machine with `sudo cedana login --with-key`, which reads it from standard input.

A machine that is in a cluster needs no login: its Cedana helper opens the socket `/run/cedana/door.sock`, which only root can open, and `cedana` reaches the spoke through that. There is no URL and no token to set there.

# Installation

For now, you can either install the daemon from source, or use the released binaries.

## Prerequisites

Since Cedana depends on [CRIU](https://criu.org), you will need to ensure its dependencies are installed.

#### Using apt (Ubuntu/Debian)

```sh
apt-get install -y libnet-dev libprotobuf-c-dev libnl-3-dev libbsd-dev libcap-dev libseccomp-dev libgpgme11-dev libnftables-dev
```

#### Using dnf/yum (Fedora/CentOS)

```sh
yum install -y libnet-devel protobuf-c-devel libnl3-devel libbsd-devel libcap-devel libseccomp-devel gpgme-devel nftables-devel
```

## Download latest release

{% hint style="info" %}
Cedana is supported on both linux/amd64 and linux/arm64 platforms.
{% endhint %}

On Kubernetes the [Helm chart](https://github.com/cedana/cedana-helm-charts) installs the daemon on every node. For a machine of its own with the UI and an API, see [a single machine as a cluster](#a-single-machine-as-a-cluster).

To use `cedana` by itself on a machine, get a token in the Cedana UI ("Add a cluster or machine") and run:

```sh
curl -fsSL https://cloud.cedana.ai/install/cedana | sudo CEDANA_ENROLLMENT_TOKEN=<token> bash
```

It puts `cedana` in `/usr/local/bin` and logs the machine in, as `sudo cedana login <token>` does. The binary is also in the [releases](https://github.com/cedana/cedana/releases). Then install the [plugins](plugins.md) you need:

```sh
sudo cedana plugin install criu runc
```

Once is enough: the login is kept in `/etc/cedana/config.json`, which only root can read from then on. The machine is listed in the Cedana UI, where an admin can remove it; it then keeps the plugins it has and can install no more. See [authentication](authentication.md#cedana-by-itself).

## A single machine as a cluster

A single machine can be a Cedana cluster of one node, with the same API and UI as a Kubernetes or SLURM cluster. Get a token for it in the Cedana UI ("Add a cluster or machine"), then:

```sh
curl -fsSL https://cloud.cedana.ai/install/machine | sudo CEDANA_ENROLLMENT_TOKEN=<token> bash
```

The installer runs the machine's spoke (`cedana-spoke --platform=machine`), which enrolls the machine with Cedana Cloud (`https://cloud.cedana.ai`, or `CEDANA_CLOUD_URL`), then installs Cedana and its plugins (`CEDANA_PLUGINS`, `criu` by default) through it, the helper (`cedana machine helper`) and the daemon, each as a systemd service. Checkpoints go to the daemon's checkpoint directory (`/tmp` unless you [configure](configuration.md) another), or to `CEDANA_CHECKPOINT_DIR`, whose plugin is installed with it. Run the command again, without the token, to upgrade: it keeps these settings and plugins. It restarts the daemon, which ends the jobs it runs, so checkpoint them first. Your organization reaches the machine through its gateway unless `CEDANA_REMOTE_CONTROL=false`.

The machine's workloads are the daemon's jobs, started with `cedana run` or `cedana manage` (see [managed process/container](../guides/managed.md)); each belongs to the user its process runs as. The daemon takes commands from root only, and `sudo cedana run` runs the job as root: for a job of your own, start the program yourself and hand it over with `sudo cedana manage process <PID>`. Once restored, it writes its output to the job's log, which `sudo cedana ps` shows. Through the spoke you checkpoint a running job and restore a stopped one in place, and checkpoint policies act on them at an interval or in a maintenance window. A machine is never preempted, so a policy's preemption trigger does nothing on it.

The UI is served on the machine's loopback. Reach it with `ssh -L 3000:localhost:3000 <machine>`, open `http://localhost:3000`, and sign in with the token `cedana machine session` prints (see [authentication](authentication.md#a-single-machine)).

To uninstall, stop the services and deregister the machine. Cedana Cloud keeps its usage, and the same token enrolls it again later as long as `/var/lib/cedana-spoke` is still there: it holds the machine's cluster id, and Cedana Cloud refuses the token from another one. Pass `--cloud=$CEDANA_CLOUD_URL` if you installed with one.

```sh
sudo systemctl disable --now cedana-machine-helper cedana cedana-spoke
sudo cedana-spoke deregister --platform=machine --enrollment-token-file=/etc/cedana/enrollment-token
```

To remove the machine's identity and history for good, also delete `/var/lib/cedana-spoke` and `/etc/cedana`. Installing it again then needs a new enrollment token.

## Build from source

Clone the [cedana repository](https://github.com/cedana/cedana) and navigate into it.

#### Build

```sh
make cedana
```

#### Install

```sh
make install
```

{% hint style="info" %}
Try `make help` to see all available targets.
{% endhint %}

## Install CRIU

{% hint style="success" %}
Log in first with `sudo cedana login <token>` (see [above](#download-latest-release)). In a cluster there is no need: a SLURM node reaches the registry through the spoke, and on Kubernetes the chart installs plugins itself. See [plugins](plugins.md) for more information.
{% endhint %}

A modified version of CRIU is shipped as a plugin for Cedana, so you don't need to install it separately. You can simply do:

```sh
sudo cedana plugin install criu
```

This version of CRIU is recommended, and some features need it, such as the [checkpoint/restore streamer](../guides/streamer.md). Without it, Cedana uses the `criu` in your `PATH`, 3.0 or newer.

{% hint style="info" %}
To install CRIU independently, see the [CRIU installation guide](https://criu.org/Installation).
{% endhint %}

## Start the daemon

{% hint style="warning" %}
The daemon requires root privileges for checkpoint/restore operations. Check the [CLI reference](../references/cli/cedana.md) for all options.
{% endhint %}

#### Direct

You can directly start the daemon with:

```sh
sudo cedana daemon start
```

#### Systemd

If you're a _systemd_ user, you may also install it as a service (if built from source):

```sh
make install-service
```

{% hint style="info" %}
Try `make help` to see all available targets.
{% endhint %}

## Health check the daemon

The daemon can be health checked to ensure it fully supports the system and is ready to accept requests. See [health checks](health.md) for more information.

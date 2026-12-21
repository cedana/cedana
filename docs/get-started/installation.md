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

Using public installer, which downloads Cedana and its plugins through your connection (see [configuration](configuration.md)): set `CEDANA_CONNECTION_URL` and `CEDANA_CONNECTION_AUTH_TOKEN`, or have them in `/etc/cedana/config.json`.

```sh
export CEDANA_CONNECTION_URL=<url> CEDANA_CONNECTION_AUTH_TOKEN=<token>
curl -fsSL https://github.com/cedana/cedana/releases/latest/download/install-release.sh | sudo -E bash
```

{% hint style="info" %}
You can also find the latest binaries at [releases](https://github.com/cedana/cedana/releases). Ensure `/usr/local/bin` is in your `PATH`.
{% endhint %}

## A single machine as a cluster

A single machine can be a Cedana cluster of one node, with the same API and UI as a Kubernetes or SLURM cluster. Create an enrollment token for it in the Cedana UI, then:

```sh
export CEDANA_ENROLLMENT_TOKEN=<token>
curl -fsSL https://github.com/cedana/cedana/releases/latest/download/install-release.sh | sudo -E bash
```

The installer runs the machine's spoke (`cedana-spoke --platform=machine`), which enrolls the machine with Cedana Cloud (`https://cloud.cedana.ai`, or `CEDANA_CLOUD_URL`), then installs Cedana and its plugins (`CEDANA_PLUGINS`, `criu` by default) through it, the node agent (`cedana machine agent`) and the daemon, each as a systemd service. Checkpoints go to the daemon's checkpoint directory, or to `CEDANA_STORAGE` (such as `cedana://`); your organization reaches the machine through its gateway unless `CEDANA_REMOTE_CONTROL=false`.

The machine's workloads are the daemon's jobs, started with `cedana run` or `cedana manage` (see [managed process/container](../guides/managed.md)); each belongs to the user its process runs as. Through the spoke you checkpoint a running job and restore a stopped one in place, and checkpoint policies act on them as on any cluster.

The UI is served on the machine's loopback. Reach it with `ssh -L 3000:localhost:3000 <machine>`, open `http://localhost:3000`, and sign in with the token `cedana machine session` prints (see [authentication](authentication.md#a-single-machine)).

To uninstall, stop the services and deregister the machine. Cedana Cloud keeps its usage, and the same token enrolls it again later. Pass `--cloud=$CEDANA_CLOUD_URL` if you installed with one.

```sh
sudo systemctl disable --now cedana-machine-agent cedana cedana-spoke
sudo cedana-spoke deregister --platform=machine --enrollment-token-file=/etc/cedana/enrollment-token
```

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
Installing a plugin from the online registry needs a connection to Cedana (see [authentication](authentication.md)); on Kubernetes the chart installs plugins itself. See [plugins](plugins.md) for more information.
{% endhint %}

A modified version of CRIU is shipped as a plugin for Cedana, so you don't need to install it separately. You can simply do:

```sh
sudo cedana plugin install criu
```

This version of CRIU is not a requirement for Cedana, but it is recommended for certain features, such as [checkpoint/restore streamer](../guides/streamer.md).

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

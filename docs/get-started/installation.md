---
icon: download
cover:
  light: ../.gitbook/assets/banner-get-started-light.png
  dark: ../.gitbook/assets/banner-get-started-dark.png
coverY: 0
layout:
  width: default
  cover:
    visible: true
    size: hero
    mask: none
  title:
    visible: true
  description:
    visible: true
  tableOfContents:
    visible: true
  outline:
    visible: true
  pagination:
    visible: true
  metadata:
    visible: true
  tags:
    visible: true
  actions:
    visible: true
  anchors:
    visible: true
---

# Installation

Install the daemon from a released binary or build it from source, then start it.

{% hint style="info" icon="microchip" %}
Cedana is supported on both linux/amd64 and linux/arm64 platforms.
{% endhint %}

{% stepper %}
{% step %}
## Prerequisites

Since Cedana depends on [CRIU](https://criu.org), you will need to ensure its dependencies are installed.

{% tabs %}
{% tab title="apt (Ubuntu/Debian)" %}
```sh
apt-get install -y libnet-dev libprotobuf-c-dev libnl-3-dev libbsd-dev libcap-dev libseccomp-dev libgpgme11-dev libnftables-dev
```
{% endtab %}

{% tab title="dnf/yum (Fedora/CentOS)" %}
```sh
yum install -y libnet-devel protobuf-c-devel libnl3-devel libbsd-devel libcap-devel libseccomp-devel gpgme-devel nftables-devel
```
{% endtab %}
{% endtabs %}
{% endstep %}

{% step %}
## Install Cedana

Either download the latest release, or build from source.

### Download latest release

{% tabs %}
{% tab title="Public installer" %}
```sh
curl -fsSL https://github.com/cedana/cedana/releases/latest/download/install-release.sh | sudo -E bash
```
{% endtab %}

{% tab title="Authenticated installer" %}
See [Authentication](authentication.md) for how to get a token.

```sh
export CEDANA_URL=https://myorg.cedana.ai/v1
export CEDANA_AUTH_TOKEN=your_auth_token

curl -fsSL "${CEDANA_URL}/install?version=latest" -H "Authorization: Bearer ${CEDANA_AUTH_TOKEN}" | sudo -E bash
```
{% endtab %}

{% tab title="Alpha version" %}
```sh
export CEDANA_URL=https://myorg.cedana.ai/v1
export CEDANA_AUTH_TOKEN=your_auth_token

curl -fsSL "${CEDANA_URL}/install?build=alpha&version=main" -H "Authorization: Bearer ${CEDANA_AUTH_TOKEN}" | sudo -E bash
```
{% endtab %}
{% endtabs %}

{% hint style="info" icon="download" %}
You can also find the latest binaries at [releases](https://github.com/cedana/cedana/releases). Ensure `/usr/local/bin` is in your `PATH`.
{% endhint %}

### Build from source

Clone the [cedana repository](https://github.com/cedana/cedana) and navigate into it, then build and install:

```sh
make cedana
make install
```

{% hint style="info" icon="lightbulb" %}
Try `make help` to see all available targets.
{% endhint %}
{% endstep %}

{% step %}
## Install CRIU

{% hint style="info" icon="key" %}
To install a plugin from the online registry, you need to be [authenticated](authentication.md). See [plugins](plugins.md) for more information.
{% endhint %}

A modified version of CRIU is shipped as a plugin for Cedana, so you don't need to install it separately. You can simply do:

```sh
sudo cedana plugin install criu
```

This version of CRIU is not a requirement for Cedana, but it is recommended for certain features, such as [checkpoint/restore streamer](../guides/streamer.md).

{% hint style="info" icon="book-open" %}
To install CRIU independently, see the [CRIU installation guide](https://criu.org/Installation).
{% endhint %}
{% endstep %}

{% step %}
## Start the daemon

{% hint style="warning" %}
The daemon requires root privileges for checkpoint/restore operations. Check the [CLI reference](../references/cli/cedana.md) for all options.
{% endhint %}

{% tabs %}
{% tab title="Direct" %}
```sh
sudo cedana daemon start
```
{% endtab %}

{% tab title="Systemd" %}
If you're a _systemd_ user, you may also install it as a service (if built from source):

```sh
make install-service
```
{% endtab %}
{% endtabs %}
{% endstep %}

{% step %}
## Health check the daemon

The daemon can be health checked to ensure it fully supports the system and is ready to accept requests. See [health checks](health.md) for more information.
{% endstep %}
{% endstepper %}

## Next steps

{% content-ref url="authentication.md" %}
[authentication.md](authentication.md)
{% endcontent-ref %}

{% content-ref url="../guides/managed.md" %}
[managed.md](../guides/managed.md)
{% endcontent-ref %}

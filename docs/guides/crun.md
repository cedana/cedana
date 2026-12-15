---
description: Checkpoint and restore crun containers.
icon: box-open
---

# Checkpoint/restore crun

{% hint style="info" icon="circle-check" %}
crun is CLI-compatible with runc, so checkpoint/restore for crun containers works just like for [runc](runc.md) containers. Containers checkpointed or restored with Cedana remain fully manageable with the crun CLI (`crun state`, `crun kill`, `crun delete`, etc.).
{% endhint %}

## Prerequisites

1. Create an account with Cedana, to get access to the GPU plugin. See [authentication](../get-started/authentication.md).
2. Set the Cedana URL & authentication token in the [configuration](../get-started/configuration.md).
3. Install the **crun** plugin with `sudo cedana plugin install crun`.
4. Ensure the daemon is running, see [installation](../get-started/installation.md).
5. Do a health check to ensure the plugin is ready, see [health checks](../get-started/health.md).

## Basic

{% stepper %}
{% step %}
Run a new crun container, for example:

```sh
sudo crun run --detach --bundle ./my-bundle <container_id>
```
{% endstep %}

{% step %}
Checkpoint:

```sh
cedana dump crun <container_id> --dir <dump-dir>
```
{% endstep %}

{% step %}
Restore:

```sh
cedana restore crun --bundle ./my-bundle --path <path-to-dump>
```
{% endstep %}
{% endstepper %}

## Managed

{% stepper %}
{% step %}
Run a new managed crun container:

```sh
cedana run crun --attach --jid <job_id> --bundle ./my-bundle
```
{% endstep %}

{% step %}
Checkpoint:

```sh
cedana dump job <job_id>
```
{% endstep %}

{% step %}
Restore:

```sh
cedana restore job --attach <job_id>
```
{% endstep %}
{% endstepper %}

## GPU support

Just like for processes, as explained in [checkpoint/restore with GPUs](gpu.md), GPU support is also available for managed crun containers.

{% stepper %}
{% step %}
Run a new managed crun container with GPU support:

```sh
cedana run crun --attach --gpu-enabled --jid <job_id> --bundle ./my-bundle
```
{% endstep %}

{% step %}
Checkpoint:

```sh
cedana dump job <job_id>
```
{% endstep %}

{% step %}
Restore:

```sh
cedana restore job --attach <job_id>
```
{% endstep %}
{% endstepper %}

## Under containerd

crun containers created through containerd (with a runtime configured with `BinaryName = "crun"`) are automatically detected and handled by the crun plugin when checkpointing/restoring through the [containerd plugin](containerd.md).

{% hint style="info" icon="terminal" %}
For all available CLI options, see [CLI reference](../references/cli/cedana.md). Directly interacting with daemon is also possible through gRPC, see [API reference](../references/api.md).
{% endhint %}

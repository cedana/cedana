---
description: Checkpoint and restore runc containers.
icon: cube
---

# Checkpoint/restore runc

{% hint style="info" icon="circle-check" %}
Containers checkpointed or restored with Cedana remain fully manageable with the runc CLI (`runc state`, `runc kill`, `runc delete`, etc.).
{% endhint %}

## Prerequisites

1. Create an account with Cedana, to get access to the GPU plugin. See [authentication](../get-started/authentication.md).
2. Set the Cedana URL & authentication token in the [configuration](../get-started/configuration.md).
3. Install the **runc** plugin with `sudo cedana plugin install runc`.
4. Ensure the daemon is running, see [installation](../get-started/installation.md).
5. Do a health check to ensure the plugin is ready, see [health checks](../get-started/health.md).

## Basic

{% stepper %}
{% step %}
Run a new runc container, for example:

```sh
sudo runc run --detach <container_id> --bundle ./my-bundle
```
{% endstep %}

{% step %}
Checkpoint:

```sh
cedana dump runc <container_id> --dir <dump-dir>
```
{% endstep %}

{% step %}
Restore:

```sh
cedana restore runc --bundle ./my-bundle --path <path-to-dump>
```
{% endstep %}
{% endstepper %}

## Managed

{% stepper %}
{% step %}
Run a new managed runc container:

```sh
cedana run runc --attach --jid <job_id> --bundle ./my-bundle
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

Just like for processes, as explained in [checkpoint/restore with GPUs](gpu.md), GPU support is also available for managed runc containers.

{% stepper %}
{% step %}
Run a new managed runc container with GPU support:

```sh
cedana run runc --attach --gpu-enabled --jid <job_id> --bundle ./my-bundle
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

{% hint style="info" icon="terminal" %}
For all available CLI options, see [CLI reference](../references/cli/cedana.md). Directly interacting with daemon is also possible through gRPC, see [API reference](../references/api.md).
{% endhint %}

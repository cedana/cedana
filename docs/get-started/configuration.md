---
description: Configure the daemon with a config file, environment variables or flags.
icon: sliders
---

# Configuration

Cedana configuration lives in `/etc/cedana/config.json`. You can initialize this file with default values by using the `--init-config` flag (e.g. `sudo cedana daemon start --init-config`). Any configuration in environment variables will override the default values when this file is initialized. You may also merge currently set environment variables into an existing configuration file with the `--merge-config` flag (e.g. `sudo cedana daemon start --merge-config`).

## Environment variables

You may also override the configuration file using environment variables. The environment variables are prefixed with `CEDANA_` and are in uppercase. For example, `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. Similarly, `Connection.URL` can be set with `CEDANA_CONNECTION_URL`, or its alias `CEDANA_URL`.

Each of the below fields can also be set through an environment variable with the same name, prefixed, and in uppercase. E.g. `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. The `env_aliases` tag below specifies alternative (alias) environment variable names (comma-separated).

## [Config](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L47)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L47" %}

## [CRIU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L126-L139)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L126-L139" %}

## [Checkpoint](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L85-L101)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L85-L101" %}

## [Client](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L121-L124)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L121-L124" %}

## [Connection](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L76-L83)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L76-L83" %}

## [DB](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L103-L108)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L103-L108" %}

## [GPU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L141-L190)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L141-L190" %}

## [Plugins](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L192-L201)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L192-L201" %}

## [Profiling](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L110-L119)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L110-L119" %}

## [AWS](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L203-L214)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L203-L214" %}

## [SLURM](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L49-L62)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L49-L62" %}

## [CSX](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L216-L219)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L216-L219" %}

## [K8s](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L64-L74)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L64-L74" %}

# Configuration

Cedana configuration lives in `/etc/cedana/config.json`. You can initialize this file with default values by using the `--init-config` flag (e.g. `sudo cedana daemon start --init-config`). Any configuration in environment variables will override the default values when this file is initialized. You may also merge currently set environment variables into an existing configuration file with the `--merge-config` flag (e.g. `sudo cedana daemon start --merge-config`).

## Environment variables

You may also override the configuration file using environment variables. The environment variables are prefixed with `CEDANA_` and are in uppercase. For example, `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. Similarly, `Connection.URL` can be set with `CEDANA_CONNECTION_URL`, or its alias `CEDANA_URL`.

Each of the below fields can also be set through an environment variable with the same name, prefixed, and in uppercase. E.g. `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. The `env_aliases` tag below specifies alternative (alias) environment variable names (comma-separated).

## [Config](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L18-L55)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L18-L55" %}

## [CRIU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L137-L150)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L137-L150" %}

## [Checkpoint](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L96-L112)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L96-L112" %}

## [Client](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L132-L135)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L132-L135" %}

## [Connection](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L87-L94)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L87-L94" %}

## [DB](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L114-L119)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L114-L119" %}

## [GPU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L152-L201)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L152-L201" %}

## [Plugins](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L203-L212)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L203-L212" %}

## [Profiling](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L121-L130)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L121-L130" %}

## [AWS](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L214-L225)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L214-L225" %}

## [SLURM](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L57-L73)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L57-L73" %}

## [CSX](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L227-L230)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L227-L230" %}

## [K8s](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L75-L85)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L75-L85" %}

# Configuration

Cedana configuration lives in `/etc/cedana/config.json`. You can initialize this file with default values by using the `--init-config` flag (e.g. `sudo cedana daemon start --init-config`). Any configuration in environment variables will override the default values when this file is initialized. You may also merge currently set environment variables into an existing configuration file with the `--merge-config` flag (e.g. `sudo cedana daemon start --merge-config`).

Use another directory for the file with `--config-dir` or `CEDANA_CONFIG_DIR`. The `--config` flag takes a JSON string that is merged over the file for that one command.

## Environment variables

You may also override the configuration file using environment variables. The environment variables are prefixed with `CEDANA_` and are in uppercase. For example, `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. Similarly, `Connection.URL` can be set with `CEDANA_CONNECTION_URL`.

Each of the below fields can also be set through an environment variable with the same name, prefixed, and in uppercase. E.g. `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. The `env_aliases` tag below specifies alternative (alias) environment variable names (comma-separated).

## [Config](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L47)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L47" %}

## [CRIU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L136-L149)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L136-L149" %}

## [Checkpoint](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L97-L113)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L97-L113" %}

## [Client](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L131-L134)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L131-L134" %}

## [Connection](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L90-L95)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L90-L95" %}

## [DB](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L115-L118)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L115-L118" %}

## [GPU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L151-L200)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L151-L200" %}

## [Plugins](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L202-L211)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L202-L211" %}

## [Profiling](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L120-L129)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L120-L129" %}

## [AWS](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L213-L224)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L213-L224" %}

## [SLURM](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L49-L68)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L49-L68" %}

## [CSX](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L226-L229)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L226-L229" %}

## [K8s](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L70-L88)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L70-L88" %}

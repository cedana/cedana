# Configuration

Cedana configuration lives in `/etc/cedana/config.json`. You can initialize this file with default values by using the `--init-config` flag (e.g. `sudo cedana daemon start --init-config`). Any configuration in environment variables will override the default values when this file is initialized. You may also merge currently set environment variables into an existing configuration file with the `--merge-config` flag (e.g. `sudo cedana daemon start --merge-config`).

## Environment variables

You may also override the configuration file using environment variables. The environment variables are prefixed with `CEDANA_` and are in uppercase. For example, `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. Similarly, `Connection.URL` can be set with `CEDANA_CONNECTION_URL`, or its alias `CEDANA_URL`.

Each of the below fields can also be set through an environment variable with the same name, prefixed, and in uppercase. E.g. `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. The `env_aliases` tag below specifies alternative (alias) environment variable names (comma-separated).

## [Config](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L47)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L47" %}

## [CRIU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L138-L151)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L138-L151" %}

## [Checkpoint](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L99-L115)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L99-L115" %}

## [Client](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L133-L136)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L133-L136" %}

## [Connection](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L90-L97)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L90-L97" %}

## [DB](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L117-L120)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L117-L120" %}

## [GPU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L153-L202)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L153-L202" %}

## [Plugins](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L204-L213)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L204-L213" %}

## [Profiling](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L122-L131)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L122-L131" %}

## [AWS](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L215-L226)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L215-L226" %}

## [SLURM](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L49-L68)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L49-L68" %}

## [CSX](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L228-L231)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L228-L231" %}

## [K8s](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L70-L88)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L70-L88" %}

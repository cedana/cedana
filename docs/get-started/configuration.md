# Configuration

Cedana configuration lives in `/etc/cedana/config.json`. You can initialize this file with default values by using the `--init-config` flag (e.g. `sudo cedana daemon start --init-config`). Any configuration in environment variables will override the default values when this file is initialized. You may also merge currently set environment variables into an existing configuration file with the `--merge-config` flag (e.g. `sudo cedana daemon start --merge-config`).

## Environment variables

You may also override the configuration file using environment variables. The environment variables are prefixed with `CEDANA_` and are in uppercase. For example, `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. Similarly, `Connection.URL` can be set with `CEDANA_CONNECTION_URL`, or its alias `CEDANA_URL`.

Each of the below fields can also be set through an environment variable with the same name, prefixed, and in uppercase. E.g. `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. The `env_aliases` tag below specifies alternative (alias) environment variable names (comma-separated).

## [Config](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L47)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L47" %}

## [CRIU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L127-L140)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L127-L140" %}

## [Checkpoint](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L88-L104)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L88-L104" %}

## [Client](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L122-L125)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L122-L125" %}

## [Connection](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L79-L86)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L79-L86" %}

## [DB](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L106-L109)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L106-L109" %}

## [GPU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L142-L191)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L142-L191" %}

## [Plugins](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L193-L202)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L193-L202" %}

## [Profiling](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L111-L120)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L111-L120" %}

## [AWS](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L204-L215)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L204-L215" %}

## [SLURM](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L49-L62)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L49-L62" %}

## [CSX](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L217-L220)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L217-L220" %}

## [K8s](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L64-L77)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L64-L77" %}

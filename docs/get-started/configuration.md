# Configuration

Cedana configuration lives in `/etc/cedana/config.json`. You can initialize this file with default values by using the `--init-config` flag (e.g. `sudo cedana daemon start --init-config`). Any configuration in environment variables will override the default values when this file is initialized. You may also merge currently set environment variables into an existing configuration file with the `--merge-config` flag (e.g. `sudo cedana daemon start --merge-config`).

## Environment variables

You may also override the configuration file using environment variables. The environment variables are prefixed with `CEDANA_` and are in uppercase. For example, `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. Similarly, `Connection.URL` can be set with `CEDANA_CONNECTION_URL`, or its alias `CEDANA_URL`.

Each of the below fields can also be set through an environment variable with the same name, prefixed, and in uppercase. E.g. `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. The `env_aliases` tag below specifies alternative (alias) environment variable names (comma-separated).

## [Config](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L47)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L47" %}

## [CRIU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L132-L145)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L132-L145" %}

## [Checkpoint](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L93-L109)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L93-L109" %}

## [Client](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L127-L130)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L127-L130" %}

## [Connection](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L84-L91)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L84-L91" %}

## [DB](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L111-L114)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L111-L114" %}

## [GPU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L147-L196)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L147-L196" %}

## [Plugins](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L198-L207)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L198-L207" %}

## [Profiling](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L116-L125)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L116-L125" %}

## [AWS](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L209-L220)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L209-L220" %}

## [SLURM](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L49-L62)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L49-L62" %}

## [CSX](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L222-L225)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L222-L225" %}

## [K8s](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L64-L82)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L64-L82" %}

# Configuration

Cedana configuration lives in `/etc/cedana/config.json`. You can initialize this file with default values by using the `--init-config` flag (e.g. `sudo cedana daemon start --init-config`). Any configuration in environment variables will override the default values when this file is initialized. You may also merge currently set environment variables into an existing configuration file with the `--merge-config` flag (e.g. `sudo cedana daemon start --merge-config`).

## Environment variables

You may also override the configuration file using environment variables. The environment variables are prefixed with `CEDANA_` and are in uppercase. For example, `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. Similarly, `Connection.URL` can be set with `CEDANA_CONNECTION_URL`, or its alias `CEDANA_URL`.

Each of the below fields can also be set through an environment variable with the same name, prefixed, and in uppercase. E.g. `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. The `env_aliases` tag below specifies alternative (alias) environment variable names (comma-separated).

## [Config](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L47)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L47" %}

## [CRIU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L129-L142)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L129-L142" %}

## [Checkpoint](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L88-L104)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L88-L104" %}

## [Client](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L124-L127)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L124-L127" %}

## [Connection](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L79-L86)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L79-L86" %}

## [DB](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L106-L111)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L106-L111" %}

## [GPU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L144-L193)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L144-L193" %}

## [Plugins](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L195-L204)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L195-L204" %}

## [Profiling](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L113-L122)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L113-L122" %}

## [AWS](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L206-L217)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L206-L217" %}

## [SLURM](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L49-L65)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L49-L65" %}

## [CSX](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L219-L222)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L219-L222" %}

## [K8s](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L67-L77)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L67-L77" %}

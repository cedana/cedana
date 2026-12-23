# Configuration

Cedana configuration lives in `/etc/cedana/config.json`. You can initialize this file with default values by using the `--init-config` flag (e.g. `sudo cedana daemon start --init-config`). Any configuration in environment variables will override the default values when this file is initialized. You may also merge currently set environment variables into an existing configuration file with the `--merge-config` flag (e.g. `sudo cedana daemon start --merge-config`).

## Environment variables

You may also override the configuration file using environment variables. The environment variables are prefixed with `CEDANA_` and are in uppercase. For example, `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. Similarly, `Connection.URL` can be set with `CEDANA_CONNECTION_URL`, or its alias `CEDANA_URL`.

Each of the below fields can also be set through an environment variable with the same name, prefixed, and in uppercase. E.g. `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. The `env_aliases` tag below specifies alternative (alias) environment variable names (comma-separated).

## [Config](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L18-L55)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L18-L55" %}

## [CRIU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L149-L162)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L149-L162" %}

## [Checkpoint](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L99-L124)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L99-L124" %}

## [Client](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L144-L147)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L144-L147" %}

## [Connection](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L90-L97)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L90-L97" %}

## [DB](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L126-L131)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L126-L131" %}

## [GPU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L164-L213)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L164-L213" %}

## [Plugins](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L215-L224)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L215-L224" %}

## [Profiling](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L133-L142)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L133-L142" %}

## [AWS](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L226-L237)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L226-L237" %}

## [SLURM](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L57-L76)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L57-L76" %}

## [CSX](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L239-L242)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L239-L242" %}

## [K8s](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L78-L88)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L78-L88" %}

# Configuration

Cedana configuration lives in `/etc/cedana/config.json`. You can initialize this file with default values by using the `--init-config` flag (e.g. `sudo cedana daemon start --init-config`). Any configuration in environment variables will override the default values when this file is initialized. You may also merge currently set environment variables into an existing configuration file with the `--merge-config` flag (e.g. `sudo cedana daemon start --merge-config`).

## Environment variables

You may also override the configuration file using environment variables. The environment variables are prefixed with `CEDANA_` and are in uppercase. For example, `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. Similarly, `Connection.URL` can be set with `CEDANA_CONNECTION_URL`, or its alias `CEDANA_URL`.

Each of the below fields can also be set through an environment variable with the same name, prefixed, and in uppercase. E.g. `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. The `env_aliases` tag below specifies alternative (alias) environment variable names (comma-separated).

## [Config](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L54)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L54" %}

## [CRIU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L145-L158)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L145-L158" %}

## [Checkpoint](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L92-L120)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L92-L120" %}

## [Client](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L140-L143)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L140-L143" %}

## [Connection](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L83-L90)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L83-L90" %}

## [DB](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L122-L127)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L122-L127" %}

## [GPU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L160-L209)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L160-L209" %}

## [Plugins](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L211-L220)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L211-L220" %}

## [Profiling](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L129-L138)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L129-L138" %}

## [AWS](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L222-L233)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L222-L233" %}

## [SLURM](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L56-L69)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L56-L69" %}

## [CSX](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L235-L238)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L235-L238" %}

## [K8s](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L71-L81)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L71-L81" %}

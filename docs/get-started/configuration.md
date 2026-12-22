# Configuration

Cedana configuration lives in `/etc/cedana/config.json`. You can initialize this file with default values by using the `--init-config` flag (e.g. `sudo cedana daemon start --init-config`). Any configuration in environment variables will override the default values when this file is initialized. You may also merge currently set environment variables into an existing configuration file with the `--merge-config` flag (e.g. `sudo cedana daemon start --merge-config`). The file is created readable by every user, and holds whatever those variables do: keep secrets out of it, or make it readable by root alone.

Use another directory for the file with `--config-dir` or `CEDANA_CONFIG_DIR`. The `--config` flag takes a JSON string that is merged over the file for that one command.

## Environment variables

Environment variables override the configuration file, and `--config`. Each of the below fields can be set through one with the same name, prefixed with `CEDANA_` and in uppercase, with underscores between words. E.g. `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`, and `Client.WaitForReady` with `CEDANA_CLIENT_WAIT_FOR_READY`. The `env_aliases` tag below specifies alternative (alias) environment variable names (comma-separated).

## [Config](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L48)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L48" %}

## [CRIU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L126-L139)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L126-L139" %}

## [Checkpoint](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L87-L103)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L87-L103" %}

## [Client](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L121-L124)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L121-L124" %}

## [DB](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L105-L108)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L105-L108" %}

## [GPU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L141-L190)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L141-L190" %}

## [Plugins](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L192-L201)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L192-L201" %}

## [Profiling](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L110-L119)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L110-L119" %}

## [AWS](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L203-L214)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L203-L214" %}

## [SLURM](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L50-L68)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L50-L68" %}

## [CSX](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L216-L219)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L216-L219" %}

## [K8s](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L70-L85)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L70-L85" %}

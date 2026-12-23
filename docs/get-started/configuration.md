# Configuration

Cedana configuration lives in `/etc/cedana/config.json`. You can initialize this file with default values by using the `--init-config` flag (e.g. `sudo cedana daemon start --init-config`). Any configuration in environment variables will override the default values when this file is initialized. You may also merge currently set environment variables into an existing configuration file with the `--merge-config` flag (e.g. `sudo cedana daemon start --merge-config`). The file is created readable by every user, and holds whatever those variables do: keep secrets out of it, or make it readable by root alone.

Use another directory for the file with `--config-dir` or `CEDANA_CONFIG_DIR`. The `--config` flag takes a JSON string that is merged over the file for that one command.

## Environment variables

Environment variables override the configuration file, and `--config`. Each of the below fields can be set through one with the same name, prefixed with `CEDANA_` and in uppercase, with underscores between words. E.g. `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`, and `Client.WaitForReady` with `CEDANA_CLIENT_WAIT_FOR_READY`. The `env_aliases` tag below specifies alternative (alias) environment variable names (comma-separated).

## [Config](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L48)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L48" %}

## [CRIU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L135-L148)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L135-L148" %}

## [Checkpoint](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L87-L112)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L87-L112" %}

## [Client](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L130-L133)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L130-L133" %}

## [DB](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L114-L117)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L114-L117" %}

## [GPU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L150-L199)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L150-L199" %}

## [Plugins](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L201-L210)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L201-L210" %}

## [Profiling](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L119-L128)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L119-L128" %}

## [AWS](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L212-L223)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L212-L223" %}

## [SLURM](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L50-L68)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L50-L68" %}

## [CSX](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L225-L228)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L225-L228" %}

## [K8s](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L70-L85)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L70-L85" %}

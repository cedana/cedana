# Configuration

Cedana configuration lives in `/etc/cedana/config.json`. You can initialize this file with default values by using the `--init-config` flag (e.g. `sudo cedana daemon start --init-config`). Any configuration in environment variables will override the default values when this file is initialized. You may also merge currently set environment variables into an existing configuration file with the `--merge-config` flag (e.g. `sudo cedana daemon start --merge-config`). The file is created readable by every user, and holds whatever those variables do: keep secrets out of it, or make it readable by root alone.

Use another directory for the file with `--config-dir` or `CEDANA_CONFIG_DIR`. The `--config` flag takes a JSON string that is merged over the file for that one command.

## Environment variables

Environment variables override the configuration file, and `--config`. Each of the below fields can be set through one with the same name, prefixed with `CEDANA_` and in uppercase, with underscores between words. E.g. `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`, and `Client.WaitForReady` with `CEDANA_CLIENT_WAIT_FOR_READY`. The `env_aliases` tag below specifies alternative (alias) environment variable names (comma-separated).

## [Config](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L47)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L10-L47" %}

## [CRIU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L138-L151)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L138-L151" %}

## [Checkpoint](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L99-L115)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L99-L115" %}

## [Client](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L133-L136)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L133-L136" %}

## [Connection](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L92-L97)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L92-L97" %}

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

## [SLURM](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L49-L70)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L49-L70" %}

## [CSX](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L228-L231)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L228-L231" %}

## [K8s](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L72-L90)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L72-L90" %}

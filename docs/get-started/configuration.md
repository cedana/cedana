# Configuration

Cedana configuration lives in `/etc/cedana/config.json`. You can initialize this file with default values by using the `--init-config` flag (e.g. `sudo cedana daemon start --init-config`). Any configuration in environment variables will override the default values when this file is initialized. You may also merge currently set environment variables into an existing configuration file with the `--merge-config` flag (e.g. `sudo cedana daemon start --merge-config`).

## Environment variables

You may also override the configuration file using environment variables. The environment variables are prefixed with `CEDANA_` and are in uppercase. For example, `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. Similarly, `Connection.URL` can be set with `CEDANA_CONNECTION_URL`, or its alias `CEDANA_URL`.

Each of the below fields can also be set through an environment variable with the same name, prefixed, and in uppercase. E.g. `Checkpoint.Dir` can be set with `CEDANA_CHECKPOINT_DIR`. The `env_aliases` tag below specifies alternative (alias) environment variable names (comma-separated).

## [Config](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L18-L55)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L18-L55" %}

## [CRIU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L146-L159)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L146-L159" %}

## [Checkpoint](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L96-L121)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L96-L121" %}

## [Client](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L141-L144)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L141-L144" %}

## [Connection](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L87-L94)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L87-L94" %}

## [DB](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L123-L128)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L123-L128" %}

## [GPU](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L161-L210)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L161-L210" %}

## [Plugins](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L212-L221)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L212-L221" %}

## [Profiling](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L130-L139)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L130-L139" %}

## [AWS](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L223-L234)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L223-L234" %}

## [SLURM](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L57-L73)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L57-L73" %}

## [CSX](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L236-L239)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L236-L239" %}

## [K8s](https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L75-L85)

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/main/pkg/config/types.go#L75-L85" %}

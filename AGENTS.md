# AGENTS.md

Rules for whoever changes this repository, people and coding agents alike.

## Where things go

| | |
|---|---|
| `cmd/` | The CLI: flags and output. What it does is in the packages below. |
| `internal/cedana/` | The daemon. `dump.go`, `restore.go`, `run.go`, `manage.go`, `freeze.go` and `unfreeze.go` put together each request's adapters, `server.go` and `cedana.go` what they share. |
| `internal/cedana/<step>/` | The base's adapters: `criu`, `filesystem`, `process`, `network`, `job`, `streamer`, ... |
| `internal/cedana/gpu/` | Everything about GPUs. |
| `plugins/<name>/` | Everything about a runtime, a platform or a storage. |
| `pkg/` | What the daemon, the plugins and Cedana's other repositories share. |

Everything outside `internal/cedana/gpu` and `plugins/` is the **base**.

- The base never imports `internal/cedana/gpu` or a plugin, and has no logic, file format or special case for one. Only the files that put adapters together may import `internal/cedana/gpu`, and only to add its adapters and hooks. `internal/cedana/imports_test.go` fails otherwise; add a file to its list only if it puts adapters together.
- What may name a plugin in the base: the list of plugins (`pkg/plugins/registry.go`), the features a plugin can export (`pkg/features`), its section of the config (`pkg/config`), and a field of a protobuf message with the flag or column that carries it (`GPUEnabled`).
- A plugin may import the base and `internal/cedana/gpu`, and another plugin only where it extends it, as containerd does runc.

## When a base step needs something from a plugin

Add a hook that any plugin could fill, in the base's own words, and fill it in the plugin. Look for one that is there first:

- An adapter in the request's chain. Go plugins export theirs (`pkg/features/supported.go`).
- `types.Opts`: what adapters hand to those after them. `Hasher` hashes a signed checkpoint's files, `Stored.Parts` says what a plugin wrote of a dump.
- `manifest.Rule`: how a fact of a dump must relate to this machine.
- `job.Follower`: told of each job that is read or exits.
- `helper.Helper`: its fields are what a platform gives the node's helper.
- Health checks: `features.HealthChecks`, or `externalChecks` in `internal/cedana/cedana.go` for a plugin that is not a Go plugin.

Add the smallest interface that does it, next to the code that calls it. No registries or frameworks.

## Config before commands

Add a setting, not a subcommand, when a setting can do it: the daemon creates its signing key when `checkpoint.signing_key` names none, there is no command for it. A setting is a field in `pkg/config/types.go` with a comment and a default; it gets its environment variable by itself.

## Code

- Write the least code that does the job. Remove what your change leaves unused.
- Comment what the code cannot say itself: why, and what a reader would get wrong. Plain words, short sentences.
- Errors say what failed and what to do about it. Never skip an error silently on a dump or a restore.

## Tests

- Unit tests sit beside the code: `go vet ./...` and `go test ./pkg/... ./cmd ./internal/... ./plugins/...`. Use `-race` for a package with goroutines.
- `test/` holds the end-to-end tests ([docs/developer-guides/testing.md](docs/developer-guides/testing.md)). Change behaviour, and you change a test there.
- Test behaviour that matters, not each line.

## Docs that change with the code

- `docs/guides/` for behaviour.
- `make docs-gen` writes what the code already says: `docs/references/cli/` and its entries in `docs/SUMMARY.md` from the help texts, the settings in `docs/get-started/configuration.md` from the comments and defaults in `pkg/config`, the matrix in `docs/get-started/features.md` from the plugins. Change the source, not these, then run it and commit the result: the unit tests' job in CI fails when they differ.

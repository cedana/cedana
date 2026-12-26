# Profiling

The profiling system tries to be contextual and _invisible_. Profiling data is always recorded, and sent as [gRPC Metadata](https://grpc.io/docs/guides/metadata/). The CLI shows it by default: to hide it, set `profiling.enabled=false` in [configuration](../get-started/configuration.md); `profiling.path` writes it as JSON either way.

Since each adapter to a request (see [architecture](architecture.md)) is a well-defined single-responsibility function, it makes sense to profile each of them. The daemon profiles each adapter, and sends back flattened data as a gRPC trailer. For readability's sake, this profiling is completely invisible and handled by the adapter logic in `pkg/types/adapter.go` (also see `pkg/types/timer.go`). This flattened data is parsed by the `cmd` package and displayed as shown below. An example out of `cedana dump containerd ...` when profiling is enabled:

![Output from a cedana dump containerd](https://github.com/user-attachments/assets/977a5423-e4d3-423e-89af-653c72bfce03)

Above, you can see complete flow of the request before it reaches CRIU's dump function, including _which_ plugin (2nd column) the adapter belongs to. For `containerd`, you can see that the request is largely handled by the low-level runtime `runc`'s plugin. The second table above shows a compressed view of the same data, with only the total time spent in each plugin/category. Note that some components run concurrently, e.g. the streamer's parallel streams, so the time you see for them in the (flattened) data is only the time spent _waiting_ for them to finish.

In many cases, we may need to add more context to this data, or add more components to it. Helpers defined in `pkg/profiling/timing.go` can be used. A good example is adding a new component to the `storage` category in `internal/cedana/filesystem/dump_adapters.go` as seen above:

{% @github-files/github-code-block url="https://github.com/cedana/cedana/blob/9fa628d372cd71ba3bfea3437c9e3e4dc0a0bbe5/internal/cedana/filesystem/dump_adapters.go#L113-L115" %}

These helpers use the passed `context` to store profiling data. If the `context` already has parent profiling data, the data is added as a component to the parent.

## Steps

An operation's user wants fewer and other things than an adapter's author: when the processes were frozen, how long the upload took. These are its _steps_ (`pkg/profiling/step.go`), each with when it really began and how long it really took. `profiling.AddStep(ctx, "storage write", start, bytes, err)` records one when it ends. Record what takes noticeable time and has a name its user knows, under a name that stays the same.

| Step | Of | What |
| --- | --- | --- |
| `prepare` | both | everything before the first step: finding the container or process and reading its state |
| `freeze` | dump | CRIU stops the processes |
| `network lock` | dump | the container's connections are held |
| `process scan` | dump | what the frozen processes hold open |
| `group wait` | dump | within `process scan`: waiting for the pod's other containers to be frozen too |
| `process dump` | dump | the processes' memory and state |
| `rootfs dump` | dump | the files the container changed, beside the steps above |
| `gpu freeze`, `gpu dump`, `gpu unfreeze` | dump | the GPU's state, `gpu dump` beside the steps above |
| `job files dump`, `scratch directory dump` | dump | a SLURM job's own `/tmp` and scratch directory |
| `resume` or `stop` | dump | the processes run again, or end |
| `storage write` | dump | compressing and storing the dump, in one stream |
| `manifest write` | dump | the manifest, last |
| `storage read` | restore | reading and decompressing the dump, in one stream |
| `gpu attach`, `gpu restore` | restore | starting a GPU controller; the GPU's state, beside the steps below |
| `rootfs restore` | restore | the files the container had changed |
| `namespace restore`, `process restore` | restore | CRIU's |
| `post-restore` | restore | cgroups and hooks, and waiting for the GPU's state |
| `resume` | restore | the processes run |
| `finish` | both | what is left after the last step, if it takes 10 ms or more |

If metrics are enabled ([configuration](../get-started/configuration.md) `metrics: true`), the steps are the operation's OTel trace, one span each under the operation's own, and each is a line of its log. In a cluster they are also the stages of the operation the spoke shows. An operation asked for through the spoke names itself in the gRPC metadata, or in `CEDANA_OPERATION` for a process run for it alone, and its spans and log lines carry that name: log with `log.Ctx(ctx)`, not `log`, wherever there is a context.

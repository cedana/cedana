package gpu

// Defines adapters for adding GPU support to a job. GPU controller attachment is agnostic
// to the job type. GPU interception/tracing is specific to the job type. For e.g.,
// for a process, it's simply modifying the environment. For runc, it's
// modifying the config.json. Therefore:
// NOTE: Each plugin must implement its own GPU interception adapter.
// The process one is implmented here.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/features"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Adapter that adds GPU support to the request.
func Attach(gpus Manager) types.Adapter[types.Run] {
	return func(next types.Run) types.Run {
		return func(ctx context.Context, opts types.Opts, resp *daemon.RunResp, req *daemon.RunReq) (code func() <-chan int, err error) {
			if !req.GPUEnabled {
				return next(ctx, opts, resp, req)
			}

			if !opts.Plugins.IsInstalled("gpu") {
				return nil, status.Errorf(codes.FailedPrecondition, "Please install the GPU plugin to enable GPU support")
			}

			err = gpus.Sync(ctx)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to sync GPU manager: %v", err)
			}

			pid := make(chan uint32, 1)
			defer close(pid)

			var id string

			// Filled by the plugin's GPU interception below, read by the attach once the PID is sent
			ctx = context.WithValue(ctx, RUN_DEVICE_MINORS_CONTEXT_KEY, &[]int{})

			if req.GPUID != "" {
				id = req.GPUID
			} else {
				_, end := profiling.StartTimingCategory(ctx, "gpu", gpus.Attach)
				id, err = gpus.Attach(ctx, pid)
				end()
				if err != nil {
					return nil, status.Errorf(codes.Internal, "failed to attach GPU: %v", err)
				}

			}
			// Before the job starts (or CRIU restores it) and opens them
			if err = ShareWithJob(id, req.GetType(), req.UID, req.GID); err != nil {
				return nil, status.Errorf(codes.Internal, "failed to give the GPU controller's shared memory to the job: %v", err)
			}
			ctx = context.WithValue(ctx, ID_CONTEXT_KEY, id)

			code, err = next(ctx, opts, resp, req)
			if err != nil {
				return nil, err
			}

			pid <- resp.PID
			detachOnExit(ctx, opts, gpus, resp.PID, code)

			log.Ctx(ctx).Info().Uint32("PID", resp.PID).Msg("GPU support enabled for process")

			return code, nil
		}
	}
}

// detachOnExit ends the process's GPU controller after it. A daemon does that for all of them
// (ManagerPool): this is for when there is none. The command may be done before the process is, as a
// runtime's is that detaches from its container: then nobody is here to do it.
func detachOnExit(ctx context.Context, opts types.Opts, gpus Manager, pid uint32, code func() <-chan int) {
	if !opts.Serverless {
		return
	}
	ctx = context.WithoutCancel(ctx)
	exited := code()
	opts.WG.Go(func() {
		<-exited
		if !utils.PidRunning(pid) {
			detachGone(ctx, gpus, pid)
		}
	})
}

// detachGone ends the GPU controller of a process that is gone, and with it its shared memory, and waits
// for that. The one who started it and the one who dumped the process may do so at the same time.
func detachGone(ctx context.Context, gpus Manager, pid uint32) {
	var err error
	for range 100 {
		if err = gpus.Detach(ctx, pid); err == nil || !gpus.IsAttached(pid) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	log.Ctx(ctx).Warn().Err(err).Uint32("PID", pid).Msg("the GPU controller of a process that is gone goes on")
}

///////////////////////////////////////
//// Interception/Tracing Adapters ////
///////////////////////////////////////

// Adapter that adds GPU interception to the request based on the job type.
// Each plugin must implement its own support for GPU interception.
func Interception(next types.Run) types.Run {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RunResp, req *daemon.RunReq) (code func() <-chan int, err error) {
		id, ok := ctx.Value(ID_CONTEXT_KEY).(string)
		if !ok {
			if req.GPUID != "" {
				id = req.GPUID
			} else {
				return nil, status.Errorf(codes.Internal, "failed to get GPU ID from context")
			}
		}
		ctx = context.WithValue(ctx, ID_CONTEXT_KEY, id)

		plugin := opts.Plugins.Get("gpu")
		if !plugin.IsInstalled() {
			return nil, status.Errorf(codes.FailedPrecondition, "Please install the GPU plugin for GPU C/R support")
		}

		logDir, err := EnsureLogDir(id, req.UID, req.GID)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to ensure GPU log dir: %v", err)
		}

		ctx = context.WithValue(ctx, LOG_DIR_CONTEXT_KEY, logDir)

		t := req.GetType()
		switch t {
		case "process":
			next = next.With(ProcessInterception)
		default:
			// Use plugin-specific handler
			err := features.GPUInterception.IfAvailable(func(
				name string,
				pluginInterception types.Adapter[types.Run],
			) error {
				next = next.With(pluginInterception)
				return nil
			}, t)
			if err != nil {
				return nil, status.Error(codes.Unimplemented, err.Error())
			}
		}

		log.Ctx(ctx).Info().Str("plugin", "gpu").Str("ID", id).Str("type", t).Msg("enabling GPU interception")

		return next(ctx, opts, resp, req)
	}
}

// Adapter that adds GPU tracing to the request based on the job type.
// Each plugin must implement its own support for GPU tracing.
func Tracing(next types.Run) types.Run {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RunResp, req *daemon.RunReq) (code func() <-chan int, err error) {
		id, ok := ctx.Value(ID_CONTEXT_KEY).(string) // Try to use existing ID
		if !ok {
			if req.GPUID != "" {
				id = req.GPUID
			} else {
				id = uuid.New().String()
			}
		}
		ctx = context.WithValue(ctx, ID_CONTEXT_KEY, id)

		plugin := opts.Plugins.Get("gpu/tracer")
		if !plugin.IsInstalled() {
			return nil, status.Errorf(codes.FailedPrecondition, "Please install the GPU/tracer plugin for GPU tracing support")
		}

		logDir, err := EnsureLogDir(id, req.UID, req.GID)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to ensure GPU log dir: %v", err)
		}

		ctx = context.WithValue(ctx, LOG_DIR_CONTEXT_KEY, logDir)

		t := req.GetType()
		switch t {
		case "process":
			next = next.With(ProcessTracing)
		default:
			// Use plugin-specific handler
			err := features.GPUTracing.IfAvailable(func(
				name string,
				pluginTracing types.Adapter[types.Run],
			) error {
				next = next.With(pluginTracing)
				return nil
			}, t)
			if err != nil {
				return nil, status.Error(codes.Unimplemented, err.Error())
			}
		}

		log.Ctx(ctx).Info().Str("plugin", "gpu/tracer").Str("ID", id).Str("type", t).Msg("enabling GPU tracing")

		return next(ctx, opts, resp, req)
	}
}

// Adapter that adds GPU interception to a process
func ProcessInterception(next types.Run) types.Run {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RunResp, req *daemon.RunReq) (code func() <-chan int, err error) {
		id, ok := ctx.Value(ID_CONTEXT_KEY).(string)
		if !ok {
			return nil, status.Errorf(codes.Internal, "failed to get GPU ID from context")
		}
		logDir, ok := ctx.Value(LOG_DIR_CONTEXT_KEY).(string)
		if !ok {
			return nil, status.Errorf(codes.Internal, "failed to get GPU log dir from context")
		}

		plugin := opts.Plugins.Get("gpu")
		if !plugin.IsInstalled() {
			return nil, status.Errorf(codes.FailedPrecondition, "Please install the GPU plugin for GPU C/R support")
		}

		libSymlink := filepath.Join(logDir, "libcuda.so.1")
		err = os.Symlink(plugin.LibraryPaths()[0], libSymlink)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to create symlink for GPU library: %s", err)
		}

		req.Env = append(req.Env, "CEDANA_GPU_ID="+id)
		req.Env = append(req.Env, "CEDANA_GPU_LOG_DIR="+logDir)
		req.Env = append(req.Env, fmt.Sprintf("LD_PRELOAD=%s:%s", libSymlink, utils.Getenv(req.Env, "LD_PRELOAD")))
		req.Env = append(req.Env, ClientEnv(req.Env)...)

		return next(ctx, opts, resp, req)
	}
}

// Adapter that adds GPU tracing to a process
func ProcessTracing(next types.Run) types.Run {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RunResp, req *daemon.RunReq) (code func() <-chan int, err error) {
		id, ok := ctx.Value(ID_CONTEXT_KEY).(string)
		if !ok {
			return nil, status.Errorf(codes.Internal, "failed to get GPU ID from context")
		}
		logDir, ok := ctx.Value(LOG_DIR_CONTEXT_KEY).(string)
		if !ok {
			return nil, status.Errorf(codes.Internal, "failed to get GPU log dir from context")
		}

		plugin := opts.Plugins.Get("gpu/tracer")
		if !plugin.IsInstalled() {
			return nil, status.Errorf(codes.FailedPrecondition, "Please install the GPU/tracer plugin for GPU tracing support")
		}

		req.Env = append(req.Env, "CEDANA_GPU_ID="+id)
		req.Env = append(req.Env, "CEDANA_GPU_LOG_DIR="+logDir)
		req.Env = append(req.Env, fmt.Sprintf("LD_PRELOAD=%s:%s", plugin.LibraryPaths()[0], utils.Getenv(req.Env, "LD_PRELOAD")))

		return next(ctx, opts, resp, req)
	}
}

package tpu

// Adapters that add TPU support to a run. The worker spawn is agnostic to the job type. The TPU
// interception is specific to the job type, so each plugin implements its own.

import (
	"context"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/features"
	"github.com/cedana/cedana/pkg/keys"
	"github.com/cedana/cedana/pkg/pjrt"
	"github.com/cedana/cedana/pkg/types"
	"github.com/rs/zerolog/log"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Adapter that spawns the PJRT worker of a run with TPUEnabled, in the mount namespace of the
// container, once the container has its PID.
func Attach(workers *Workers) types.Adapter[types.Run] {
	return func(next types.Run) types.Run {
		return func(ctx context.Context, opts types.Opts, resp *daemon.RunResp, req *daemon.RunReq) (code func() <-chan int, err error) {
			if !req.TPUEnabled {
				return next(ctx, opts, resp, req)
			}
			if req.GPUEnabled || req.GPUTracing {
				return nil, status.Errorf(codes.InvalidArgument, "a job cannot have both GPU and TPU support")
			}
			if !opts.Plugins.IsInstalled(pjrt.PLUGIN_NAME) {
				return nil, status.Errorf(codes.FailedPrecondition, "Please install the TPU plugin to enable TPU support")
			}

			env := new([]string) // filled by the plugin's TPU interception, when the worker is spawned here
			ctx = context.WithValue(ctx, keys.TPU_CONTAINER_ENV_CONTEXT_KEY, env)

			code, err = next(ctx, opts, resp, req)
			if err != nil {
				return nil, err
			}
			if *env == nil {
				log.Debug().Str("type", req.Type).Msg("the plugin hands the TPU worker to another process")
				return code, nil
			}

			if _, _, err := workers.spawn(resp.PID, logName(req.JID, resp.PID), *env, ""); err != nil {
				unix.Kill(int(resp.PID), unix.SIGKILL)
				return nil, status.Errorf(codes.Internal, "failed to spawn TPU worker, killed PID %d: %v", resp.PID, err)
			}

			log.Info().Uint32("PID", resp.PID).Msg("TPU support enabled for process")
			return code, nil
		}
	}
}

// Adapter that adds the TPU interception of the job type: the plugin files, the socket
// directory and the environment of the PJRT proxy. Each plugin implements its own.
func Interception(next types.Run) types.Run {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RunResp, req *daemon.RunReq) (code func() <-chan int, err error) {
		t := req.GetType()
		err = features.TPUInterception.IfAvailable(func(name string, pluginInterception types.Adapter[types.Run]) error {
			next = next.With(pluginInterception)
			return nil
		}, t)
		if err != nil {
			return nil, status.Error(codes.Unimplemented, err.Error())
		}

		log.Info().Str("plugin", pjrt.PLUGIN_NAME).Str("type", t).Msg("enabling TPU interception")

		return next(ctx, opts, resp, req)
	}
}

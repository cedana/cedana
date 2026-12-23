package tpu

import (
	"context"
	"os"
	"path/filepath"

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

// Adapter that restores the PJRT worker of a checkpoint with TPUEnabled, after CRIU restores the job.
func Restore(workers *Workers) types.Adapter[types.Restore] {
	return func(next types.Restore) types.Restore {
		return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
			if !resp.GetState().GetTPUEnabled() {
				return next(ctx, opts, resp, req)
			}
			if !opts.Plugins.IsInstalled(pjrt.PLUGIN_NAME) {
				return nil, status.Errorf(codes.FailedPrecondition, "Please install the TPU plugin to restore TPU support")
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

			dir := stateDir(req.GetCriu().GetImagesDir())
			name := logName(req.GetDetails().GetJID(), resp.PID)
			if err := workers.restore(ctx, resp.PID, name, *env, dir); err != nil {
				unix.Kill(int(resp.PID), unix.SIGKILL)
				return nil, status.Errorf(codes.Internal, "failed to restore TPU state, killed restored PID %d: %v", resp.PID, err)
			}

			log.Info().Uint32("PID", resp.PID).Msg("TPU support restored for process")
			return code, nil
		}
	}
}

// Adapter that adds the TPU interception of the job type to a restore. Each plugin implements its own.
func InterceptionRestore(next types.Restore) types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		t := req.GetType()
		err = features.TPUInterceptionRestore.IfAvailable(func(name string, pluginInterception types.Adapter[types.Restore]) error {
			next = next.With(pluginInterception)
			return nil
		}, t)
		if err != nil {
			return nil, status.Error(codes.Unimplemented, err.Error())
		}

		log.Info().Str("plugin", pjrt.PLUGIN_NAME).Str("type", t).Msg("restoring TPU interception")

		return next(ctx, opts, resp, req)
	}
}

// stateDir is where the TPU state of a checkpoint is: the top of its images directory, or
// the tpu subdirectory that older builds wrote to.
func stateDir(images string) string {
	legacy := filepath.Join(images, pjrt.IMAGES_SUBDIR)
	if !hasMeta(images) && hasMeta(legacy) {
		return legacy
	}
	return images
}

func hasMeta(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "meta.bin"))
	return err == nil
}

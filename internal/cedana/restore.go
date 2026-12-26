package cedana

import (
	"context"
	"fmt"
	"strings"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/internal/cedana/criu"
	"github.com/cedana/cedana/internal/cedana/defaults"
	"github.com/cedana/cedana/internal/cedana/filesystem"
	"github.com/cedana/cedana/internal/cedana/gpu"
	"github.com/cedana/cedana/internal/cedana/job"
	"github.com/cedana/cedana/internal/cedana/network"
	"github.com/cedana/cedana/internal/cedana/process"
	"github.com/cedana/cedana/internal/cedana/streamer"
	"github.com/cedana/cedana/internal/cedana/validation"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/features"
	"github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/types"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *Server) Restore(ctx context.Context, req *daemon.RestoreReq) (*daemon.RestoreResp, error) {
	// Add adapters. The order below is the order followed before executing
	// the final handler (criu.Restore).

	middleware := types.Middleware[types.Restore]{
		defaults.FillMissingRestoreDefaults,
		validation.ValidateRestoreRequest,
		process.WritePIDFileForRestore,

		gpu.HashFiles[daemon.RestoreReq, daemon.RestoreResp],
		pluginRestoreStorage, // detects and plugs in the storage to use

		process.ReloadProcessStateForRestore,
		network.DetectNetworkOptionsForRestore,
		gpu.Restore(s.gpus),

		pluginRestoreMiddleware, // middleware from plugins

		process.InheritFilesForRestore,
		process.AddExternalMountsForRestore,
		process.SetupIO[daemon.RestoreReq, daemon.RestoreResp],
		process.ForwardSignals[daemon.RestoreReq, daemon.RestoreResp],

		criu.CheckOptsForRestore,
	}

	restore := pluginRestoreHandler().With(middleware...).With(restoreAsOwner)

	// If using job restore, or restoring as attachable. If restoring as attachable, its necessary
	// that we manage the restore job, as the IO is managed by the daemon.

	if req.GetDetails().GetJID() != "" || req.Attachable {
		restore = restore.With(job.ManageRestore(s.jobs))
	}

	restore = restore.With(criu.New[daemon.RestoreReq, daemon.RestoreResp](s.plugins))

	opts := types.Opts{
		Lifetime: s.lifetime,
		Plugins:  s.plugins,
		WG:       s.wg,
	}
	resp := &daemon.RestoreResp{}

	_, err := restore(ctx, opts, resp, req)
	if err != nil {
		return nil, err // the gRPC logger logs it
	}

	log.Ctx(ctx).Info().Uint32("PID", resp.PID).Str("type", req.Type).Msg("restore successful")
	resp.Messages = append(resp.Messages, fmt.Sprintf("Restored successfully, PID: %d", resp.PID))

	return resp, nil
}

// Restore for CedanaRoot struct which avoid the use of jobs and provides runc compatible cli usage
func (s *Cedana) Restore(req *daemon.RestoreReq) (exitCode <-chan int, resp *daemon.RestoreResp, err error) {
	// Add adapters. The order below is the order followed before executing
	// the final handler (criu.Restore).

	middleware := types.Middleware[types.Restore]{
		defaults.FillMissingRestoreDefaults,
		validation.ValidateRestoreRequest,
		process.WritePIDFileForRestore,

		gpu.HashFiles[daemon.RestoreReq, daemon.RestoreResp],
		pluginRestoreStorage, // detects and plugs in the storage to use

		process.ReloadProcessStateForRestore,
		network.DetectNetworkOptionsForRestore,
		gpu.Restore(s.gpus),

		pluginRestoreMiddleware, // middleware from plugins

		process.InheritFilesForRestore,
		process.AddExternalMountsForRestore,
		process.SetupIO[daemon.RestoreReq, daemon.RestoreResp],
		process.ForwardSignals[daemon.RestoreReq, daemon.RestoreResp],

		criu.CheckOptsForRestore,
	}

	restore := pluginRestoreHandler().With(middleware...).With(restoreAsOwner)
	restore = restore.With(criu.New[daemon.RestoreReq, daemon.RestoreResp](s.plugins))

	opts := types.Opts{
		Lifetime:   s.lifetime,
		Plugins:    s.plugins,
		WG:         s.wg,
		Serverless: true,
	}
	resp = &daemon.RestoreResp{}

	code, err := restore(s.lifetime, opts, resp, req)
	if err != nil {
		log.Error().Err(err).Str("type", req.Type).Msg("restore failed")
		return nil, nil, err
	}

	return code(), resp, nil
}

//////////////////////////
//// Helper Adapters /////
//////////////////////////

// Adapter that inserts new adapters based on the type of restore request
func pluginRestoreMiddleware(next types.Restore) types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		middleware := types.Middleware[types.Restore]{}
		t := req.Type
		switch t {
		case "process":
			middleware = append(middleware, process.DetectShellJobForRestore)
		default:
			// Insert plugin-specific middleware
			err = features.RestoreMiddleware.IfAvailable(func(
				name string,
				pluginMiddleware types.Middleware[types.Restore],
			) error {
				middleware = append(middleware, pluginMiddleware...)
				return nil
			}, t)
			if err != nil {
				return nil, status.Error(codes.Unimplemented, err.Error())
			}
		}

		return next.With(middleware...)(ctx, opts, resp, req)
	}
}

// Detects and plugs in the storage to use from the specified path,
// If path is prepended with "plugin://", it will use the plugin storage if
// an available plugin is found and supports the storage feature.
func pluginRestoreStorage(next types.Restore) types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		dir := req.GetPath()

		var storage io.Storage = &filesystem.Storage{}

		if strings.Contains(dir, "://") {
			pluginName := fmt.Sprintf("storage/%s", strings.Split(dir, "://")[0])
			err := features.Storage.IfAvailable(func(name string, newPluginStorage func(ctx context.Context) (io.Storage, error)) (err error) {
				if newPluginStorage == nil {
					return fmt.Errorf("plugin '%s' does not implement '%s'", name, features.Storage)
				}
				storage, err = newPluginStorage(ctx)
				return err
			}, pluginName)
			if err != nil {
				return nil, status.Error(codes.Unavailable, err.Error())
			}
		}

		measured := io.Measure(storage)
		opts.Storage = measured

		// Nothing is touched until the manifest says this release can restore the dump.
		m, err := manifest.Read(ctx, storage, dir)
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition,
				"no manifest for %s, so it is incomplete or was written by a release that did not write one: %v", dir, err)
		}
		installed, err := opts.Plugins.List(false)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		blocks, warnings := manifest.Check(m, manifest.Machine(installed), partRules)
		if len(blocks) > 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "cannot restore %s: %s", dir, strings.Join(blocks, "; "))
		}
		for _, warning := range warnings {
			log.Ctx(ctx).Warn().Str("path", dir).Msg(warning)
		}

		images, err := streamer.StreamedImages(ctx, storage, dir, m)
		if err != nil {
			return nil, status.Error(codes.Internal, fmt.Sprintf("failed to detect restore filesystem to use: %v", err))
		}

		if len(images) == 1 {
			return nil, status.Error(codes.Internal, "A minimum of 2 streams is required by streaming.")
		}

		filesystem := filesystem.RestoreFilesystem
		if len(images) > 1 {
			// shortcut: streamed checkpoints are not signed, sign each stream when they need to be
			switch config.Global.Checkpoint.Signing {
			case "require":
				return nil, status.Error(codes.PermissionDenied, "refusing to restore: a streamed checkpoint cannot be verified (checkpoint.signing is \"require\")")
			case "warn":
				log.Ctx(ctx).Warn().Msg("streamed checkpoint cannot be verified, restoring anyway (checkpoint.signing is \"warn\")")
			}
			filesystem = streamer.RestoreFilesystem(images)
		}

		return next.With(filesystem)(ctx, opts, resp, req)
	}
}

// Detects and returns the plugin-specific restore handler, if implemented by the
// plugin for the specified type. Otherwise, uses the default CRIU restore handler.
func pluginRestoreHandler() types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		t := req.Type
		var handler types.Restore = criu.Restore

		switch t {
		case "process":
			// Use default handler
		default:
			// Check if plugin-specific handler is available
			err = features.RestoreHandler.IfAvailable(func(name string, pluginHandler types.Restore) error {
				handler = pluginHandler
				return nil
			}, t)
			if opts.Serverless {
				supported := false
				features.ServerlessSupport.IfAvailable(func(_ string, s bool) error {
					supported = s
					return nil
				}, t)
				if !supported {
					return nil, fmt.Errorf("plugin '%s' does not support serverless restore", t)
				}
			}
			if err == nil {
				var end func()
				ctx, end = profiling.StartTimingCategory(ctx, req.Type, handler)
				defer end()
			}
		}

		// Plugin any late restore middleware if found

		switch t {
		case "process":
			// No late middleware for default process type
		default:
			// Insert plugin-specific late middleware
			features.RestoreMiddlewareLate.IfAvailable(func(
				name string,
				pluginMiddleware types.Middleware[types.Restore],
			) error {
				handler = handler.With(pluginMiddleware...)
				return nil
			}, t)
		}

		// Plugin GPU adapters if required

		if resp.GetState().GetGPUEnabled() {
			handler = handler.With(gpu.InterceptionRestore)
		}

		// TODO: Add GPU tracing restore adapter. Requires update to state proto.

		return handler(ctx, opts, resp, req)
	}
}

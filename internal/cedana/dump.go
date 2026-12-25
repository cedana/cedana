package cedana

import (
	"context"
	"fmt"
	"strings"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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
)

func (s *Server) Dump(ctx context.Context, req *daemon.DumpReq) (*daemon.DumpResp, error) {
	// The order below is the order followed before executing
	// the final handler (criu.Dump).

	middleware := types.Middleware[types.Dump]{
		defaults.FillMissingDumpDefaults,
		validation.ValidateDumpRequest,
		criu.SeizeTogetherForDump,

		gpu.HashFiles[daemon.DumpReq, daemon.DumpResp],
		pluginDumpStorage,    // detects and plugs in the storage to use
		pluginDumpMiddleware, // middleware from plugins

		// By now we should have the PID
		process.FillProcessStateForDump,
		process.DetectIOUringForDump,
		process.AddExternalFilesForDump,
		process.AddExternalMountsForDump,
		network.DetectNetworkOptionsForDump,
		gpu.Dump(s.gpus),

		process.SaveProcessStateForDump,
		criu.CheckOptsForDump,
	}

	dump := pluginDumpHandler().With(middleware...)

	if req.GetDetails().GetJID() != "" { // If using job dump
		dump = dump.With(job.ManageDump(s.jobs))
	}

	dump = dump.With(criu.New[daemon.DumpReq, daemon.DumpResp](s.plugins))

	opts := types.Opts{
		Lifetime: s.lifetime,
		Plugins:  s.plugins,
		WG:       s.wg,
	}
	resp := &daemon.DumpResp{}

	_, err := dump(ctx, opts, resp, req)
	if err != nil {
		return nil, err // the gRPC logger logs it
	}

	log.Ctx(ctx).Info().Strs("paths", resp.Paths).Str("type", req.Type).Msg("dump successful")
	for _, path := range resp.Paths {
		resp.Messages = append(resp.Messages, "Dumped to "+path)
	}

	return resp, nil
}

func (s *Cedana) Dump(req *daemon.DumpReq) (*daemon.DumpResp, error) {
	// The order below is the order followed before executing
	// the final handler (criu.Dump).

	middleware := types.Middleware[types.Dump]{
		defaults.FillMissingDumpDefaults,
		validation.ValidateDumpRequest,

		gpu.HashFiles[daemon.DumpReq, daemon.DumpResp],
		pluginDumpStorage,    // detects and plugs in the storage to use
		pluginDumpMiddleware, // middleware from plugins

		// By now we should have the PID
		process.FillProcessStateForDump,
		process.DetectIOUringForDump,
		process.AddExternalFilesForDump,
		process.AddExternalMountsForDump,
		network.DetectNetworkOptionsForDump,
		gpu.Dump(s.gpus),

		process.SaveProcessStateForDump,
		criu.CheckOptsForDump,
	}

	dump := pluginDumpHandler().With(middleware...)

	dump = dump.With(criu.New[daemon.DumpReq, daemon.DumpResp](s.plugins))

	opts := types.Opts{
		Lifetime:   s.lifetime,
		Plugins:    s.plugins,
		WG:         s.wg,
		Serverless: true,
	}
	resp := &daemon.DumpResp{}

	_, err := dump(s.lifetime, opts, resp, req)
	if err != nil {
		log.Error().Err(err).Str("type", req.Type).Msg("dump failed")
		return nil, err
	}

	for _, path := range resp.Paths {
		resp.Messages = append(resp.Messages, "Dumped to "+path)
	}

	return resp, nil
}

//////////////////////////
//// Helper Adapters /////
//////////////////////////

// Adapter that inserts new adapters after itself based on the type of dump.
func pluginDumpMiddleware(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		middleware := types.Middleware[types.Dump]{}
		t := req.GetType()
		switch t {
		case "process":
			middleware = append(
				middleware,
				process.SetPIDForDump,
				process.DetectShellJobForDump,
			)
		default:
			// Insert plugin-specific middleware
			err = features.DumpMiddleware.IfAvailable(func(
				name string,
				pluginMiddleware types.Middleware[types.Dump],
			) error {
				middleware = append(middleware, pluginMiddleware...)
				return nil
			}, t)
			if err != nil {
				return nil, status.Error(codes.Unavailable, err.Error())
			}
		}
		return next.With(middleware...)(ctx, opts, resp, req)
	}
}

// Detects and plugs in the storage to use from the specified path,
// If path is prepended with "plugin://", it will use the plugin storage if
// an available plugin is found and supports the storage feature.
func pluginDumpStorage(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		dir := req.GetDir()

		var storage io.Storage = &filesystem.Storage{}
		tier := filesystem.Tier(dir)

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
			// A plugin that does not declare its tier is taken to be on this machine alone.
			tier = ""
			if err := features.StorageTier.IfAvailable(func(_ string, declared string) error {
				tier = declared
				return nil
			}, pluginName); err != nil {
				log.Ctx(ctx).Debug().Err(err).Str("plugin", pluginName).Msg("storage plugin declares no tier")
			}
		}
		resp.StorageTier = tier

		measured := io.Measure(storage)
		opts.Storage = measured

		streams := req.Streams
		if streams == 0 {
			streams = config.Global.Checkpoint.Streams
		}

		if streams == 1 {
			return nil, status.Error(codes.InvalidArgument, "A minimum of 2 streams are required for streaming. Specify 0 to disable streaming.")
		}

		dumpFilesystem := filesystem.DumpFilesystem
		if streams > 1 {
			if config.Global.Checkpoint.SigningKey != "" {
				log.Ctx(ctx).Warn().Msg("streamed checkpoints are not signed, checkpoint.signing_key is ignored for this dump")
			}
			dumpFilesystem = streamer.DumpFilesystem(streams)
		}

		stored := &types.Stored{Parts: map[string]*daemon.Part{}}
		opts.Stored = stored
		paths := len(resp.Paths)

		code, err = next.With(dumpFilesystem)(ctx, opts, resp, req)
		if err != nil || req.Action != daemon.DumpAction_DUMP || len(resp.Paths) == paths {
			return code, err
		}

		// The manifest goes in last, so that a dump with one is known to be complete.
		writeManifest := func(ctx context.Context) error {
			installed, err := opts.Plugins.List(false)
			if err != nil {
				return err
			}
			path := resp.Paths[paths]
			err = manifest.Write(ctx, storage, manifest.New(req, resp, path, stored.Size, stored.Parts, installed))
			if err != nil || storage.IsRemote() || strings.Contains(path, "://") {
				return err
			}
			filesystem.GiveAlong(ctx, manifest.Path(path), path)
			return nil
		}

		// An async dump returns before storage is done, so it reports no storage metrics: the
		// operation has ended by then, and the scan that later finds the manifest updates only
		// the checkpoint.
		if stored.Done != nil {
			manifestCtx := context.WithoutCancel(ctx)
			opts.WG.Go(func() {
				if <-stored.Done != nil {
					return // already logged; the dump stays without a manifest
				}
				if err := writeManifest(manifestCtx); err != nil {
					log.Ctx(ctx).Error().Err(err).Str("path", resp.Paths[paths]).Msg("failed to write dump manifest")
				}
			})
			return code, nil
		}

		resp.StorageMetrics = measured.Report(ctx, stored.Size)

		start := time.Now()
		err = writeManifest(ctx)
		profiling.AddStep(ctx, "manifest write", start, 0, err)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to write dump manifest: %v", err)
		}

		return code, nil
	}
}

// Detects and returns the plugin-specific dump handler, if implemented by the
// plugin for the specified type. Otherwise, uses the default CRIU dump handler.
func pluginDumpHandler() types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		t := req.Type
		handler := criu.Dump

		switch t {
		case "process":
			// Use default handler
		default:
			// Check if plugin-specific handler is available
			err := features.DumpHandler.IfAvailable(func(name string, pluginHandler types.Dump) error {
				handler = pluginHandler
				return nil
			}, t)

			if err == nil {
				var end func()
				ctx, end = profiling.StartTimingCategory(ctx, req.Type, handler)
				defer end()
			}
		}

		return handler(ctx, opts, resp, req)
	}
}

package streamer

import (
	"context"
	"os"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/types"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func RestoreFilesystem(streams int32) types.Adapter[types.Restore] {
	return func(next types.Restore) types.Restore {
		return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
			storage := opts.Storage
			path := req.GetPath()

			var imagesDirectory string

			if !storage.IsRemote() {
				stat, err := os.Stat(path)
				if err != nil {
					return nil, status.Errorf(codes.NotFound, "path error: %s", path)
				}
				if !stat.IsDir() {
					return nil, status.Errorf(codes.InvalidArgument, "path must be a directory containing streamed images")
				}
				imagesDirectory = path
			} else {
				// For remote storage, we create a temporary directory for CRIU
				imagesDirectory, err = os.MkdirTemp("", "restore-\\*")
				if err != nil {
					return nil, status.Errorf(codes.Internal, "failed to create temp restore dir: %v", err)
				}
				defer os.RemoveAll(imagesDirectory)
			}

			// Streamer also requires Cedana's CRIU version until the Stream proto option
			// is merged into CRIU upstream.
			if !opts.Plugins.IsInstalled("criu") {
				return nil, status.Errorf(
					codes.FailedPrecondition,
					"Streaming C/R requires the CRIU plugin to be installed. Default CRIU is not supported yet.",
				)
			}

			dir, err := os.Open(imagesDirectory)
			if err != nil {
				os.RemoveAll(imagesDirectory)
				return nil, status.Errorf(codes.Internal, "failed to open dump dir: %v", err)
			}
			defer dir.Close()

			if req.GetCriu() == nil {
				req.Criu = &criu_proto.CriuOpts{}
			}

			req.Criu.ImagesDir = proto.String(imagesDirectory)
			req.Criu.ImagesDirFd = proto.Int32(int32(dir.Fd()))
			req.Criu.Stream = proto.Bool(true)

			// Setup dump fs that can be used by future adapters to directly read write/extra files
			// to the dump directory. Here, instead of OsFs we use the streamer's Fs implementation
			// that handles all read/writes directly through streaming.
			var imgStreamer *plugins.Plugin
			if imgStreamer = opts.Plugins.Get("streamer"); !imgStreamer.IsInstalled() {
				return nil, status.Errorf(
					codes.FailedPrecondition,
					"Provided checkpoint path requires streaming. Please install the streamer plugin to use streaming C/R",
				)
			}

			// Nothing has read the checkpoint yet. A streamed one is never read as a whole: each
			// shard is checked as it is read, a chunk at a time, and a chunk that differs from the
			// signed manifest fails the read (also under "warn"), so none of it reaches the restore.
			if mode := config.Global.Checkpoint.Signing; mode == "warn" || mode == "require" {
				verified, err := verify(ctx, storage, req.Path, config.Global.Checkpoint.TrustedKeys)
				if err == nil {
					storage = verified
					signed := verified.verifier.Manifest
					log.Info().Str("name", signed.Name).Str("host", signed.Host).Time("created", signed.Created).Msg("checkpoint signature verified")
				} else if mode == "require" {
					return nil, status.Errorf(codes.PermissionDenied, "refusing to restore: %v", err)
				} else {
					log.Warn().Err(err).Msg("checkpoint failed verification, restoring anyway (checkpoint.signing is \"warn\")")
				}
			} else if mode != "" && mode != "off" {
				return nil, status.Errorf(codes.InvalidArgument, "invalid checkpoint.signing %q (off, warn, require)", mode)
			}

			// Setup filesystem that can be used by future adapters to directly read files from the checkpoint

			var waitForIO func() error
			opts.DumpFs, waitForIO, err = NewStreamingFs(
				ctx,
				imgStreamer.BinaryPaths()[0],
				imagesDirectory,
				storage,
				req.Path,
				streams,
				READ_ONLY,
			)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to create streaming fs: %v", err)
			}

			defer func() {
				_, end := profiling.StartTimingCategory(ctx, "storage", waitForIO)
				ioErr := waitForIO()
				end()
				// A restore from a checkpoint that could not be read, or that is not the one that
				// was signed, fails in CRIU for want of the rest of it: say why
				if ioErr != nil && err != nil {
					err = status.Errorf(status.Code(err), "failed to read the checkpoint: %v: %v", ioErr, err)
				} else if ioErr != nil {
					err = status.Errorf(codes.Internal, "failed to read the checkpoint: %v", ioErr)
				}
			}()

			return next(ctx, opts, resp, req)
		}
	}
}

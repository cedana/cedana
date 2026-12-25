package streamer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/internal/cedana/filesystem"
	"github.com/cedana/cedana/pkg/config"
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/types"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// This adapter sets up the streaming filesystem for the dump, that uses the cedana-image-streamer as the backend.
func DumpFilesystem(streams int32) types.Adapter[types.Dump] {
	return func(next types.Dump) types.Dump {
		return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
			storage := opts.Storage
			dir := req.Dir
			compression := req.Compression
			if compression == "" {
				compression = config.Global.Checkpoint.Compression
			}

			// Check if compression is valid, because we don't want to fail after the dump
			// as the process would be killed.

			if _, ok := cedana_io.SUPPORTED_COMPRESSIONS[compression]; !ok {
				return nil, status.Errorf(codes.Unimplemented, "unsupported compression format '%s'", compression)
			}

			async := (req.Async || config.Global.Checkpoint.Async) && storage.IsRemote()

			// If remote storage, we instead use a temporary directory for CRIU
			if storage.IsRemote() {
				dir = os.TempDir()
			}

			// Check if the provided dir exists
			if _, err := os.Stat(dir); os.IsNotExist(err) {
				return nil, status.Errorf(codes.InvalidArgument, "dump dir does not exist: %s", dir)
			}

			// Create a new directory within the dump dir, where dump will happen
			imagesDirectory := filepath.Join(dir, req.Name)

			// Create the directory
			if err := os.Mkdir(imagesDirectory, filesystem.DUMP_DIR_PERMS); err != nil {
				return nil, status.Errorf(codes.Internal, "failed to create dump dir: %v", err)
			}
			defer func() {
				if err != nil || (storage.IsRemote() && !async) {
					os.RemoveAll(imagesDirectory)
				}
			}()
			err = os.Chmod(imagesDirectory, filesystem.DUMP_DIR_PERMS)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to chmod dump dir: %v", err)
			}

			f, err := os.Open(imagesDirectory)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to open dump dir: %v", err)
			}
			defer f.Close()

			if req.GetCriu() == nil {
				req.Criu = &criu_proto.CriuOpts{}
			}

			req.Criu.ImagesDir = proto.String(imagesDirectory)
			req.Criu.ImagesDirFd = proto.Int32(int32(f.Fd()))
			req.Criu.Stream = proto.Bool(true)

			// Streamer also requires Cedana's CRIU version until the Stream proto option
			// is merged into CRIU upstream.
			if !opts.Plugins.IsInstalled("criu") {
				return nil, status.Errorf(
					codes.FailedPrecondition,
					"Streaming C/R requires the CRIU plugin to be installed. Default CRIU is not supported yet.",
				)
			}

			// Setup dump fs that can be used by future adapters to directly read write/extra files
			// to the dump directory. Here, instead of OsFs we use the streamer's Fs implementation
			// that handles all read/writes directly through streaming.
			var imgStreamer *plugins.Plugin
			if imgStreamer = opts.Plugins.Get("streamer"); !imgStreamer.IsInstalled() {
				return nil, status.Errorf(
					codes.FailedPrecondition,
					"Please install the streamer plugin to use streaming C/R",
				)
			}

			path := req.Dir + string(os.PathSeparator) + req.Name // do not use filepath.Join as it removes a slash

			var streamStorage cedana_io.Storage
			var storagePath string

			if async {
				streamStorage = &filesystem.Storage{}
				storagePath = imagesDirectory
			} else {
				streamStorage = storage
				storagePath = path
			}

			images, err := imgNames(streams, compression)
			if err != nil {
				return nil, err
			}

			streamed, waitForIO, err := NewStreamingFs(
				ctx,
				imgStreamer.BinaryPaths()[0],
				socketDir(f),
				streamStorage,
				imgPaths(storagePath, images),
				WRITE_ONLY,
			)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to create streaming fs: %v", err)
			}
			opts.DumpFs = streamed

			// XXX: We do not differentiate between leave-running or not, because unfortunately CRIU
			// does not close the streaming file descriptors on its side when the PostDumpFunc is triggered.
			// This is why the logic here is not the same as that in `filesystem/dump_adapters.go`
			if async {
				opts.Stored.Done = make(chan error, 1)

				upload := func(ctx context.Context) error {
					var wg sync.WaitGroup
					errCh := make(chan error, streams)

					remotePaths := imgPaths(path, images)
					for i, name := range images {
						wg.Add(1)
						go func(i int) {
							defer wg.Done()

							localPath := filepath.Join(imagesDirectory, name)
							remotePath := remotePaths[i]

							src, err := streamStorage.Open(ctx, localPath)
							if err != nil {
								errCh <- fmt.Errorf("failed to open local shard %d: %w", i, err)
								return
							}
							defer src.Close()

							dst, err := storage.Create(ctx, remotePath)
							if err != nil {
								errCh <- fmt.Errorf("failed to create remote shard %d: %w", i, err)
								return
							}

							var shardErr error
							if _, err := io.Copy(dst, src); err != nil {
								shardErr = fmt.Errorf("failed to upload shard %d: %w", i, err)
							}
							// Remote storage finishes the upload on Close, so its error is the upload's.
							if err := dst.Close(); err != nil {
								shardErr = errors.Join(shardErr, fmt.Errorf("failed to finish uploading shard %d: %w", i, err))
							}
							if shardErr != nil {
								errCh <- shardErr
							}
						}(i)
					}

					wg.Wait()
					close(errCh)

					var uploadErr error
					for e := range errCh {
						uploadErr = errors.Join(uploadErr, e)
					}

					if uploadErr != nil {
						deleteFailed(ctx, storage, remotePaths)
						// The dump has returned by now: if its process is gone, the images are all that is left of it
						if !req.GetCriu().GetLeaveRunning() {
							return fmt.Errorf("%w (the images are kept in %s)", uploadErr, imagesDirectory)
						}
					}
					os.RemoveAll(imagesDirectory)
					return uploadErr
				}

				defer func() {
					err = errors.Join(err, waitForIO())
					opts.Stored.Size = streamed.written.Load()
					if err != nil {
						return
					}

					// Use a detached context for async upload since the parent request
					// context will be canceled after the dump completes.
					uploadCtx := context.WithoutCancel(ctx)

					opts.WG.Go(func() {
						log.Ctx(ctx).Info().Msg("async dump upload started")
						uploadErr := upload(uploadCtx)
						if uploadErr != nil {
							log.Ctx(ctx).Error().Err(uploadErr).Msg("async upload failed")
						}
						opts.Stored.Done <- uploadErr
					})
				}()
			} else {
				// Sync upload, wait for IO completion in PostDumpFunc
				defer func() {
					_, end := profiling.StartTimingCategory(ctx, "storage", waitForIO)
					err = errors.Join(err, waitForIO())
					end()
					opts.Stored.Size = streamed.written.Load()
					if err != nil && storage.IsRemote() { // a local one goes with its directory
						deleteFailed(ctx, storage, imgPaths(path, images))
					} else if err == nil && !storage.IsRemote() {
						err = filesystem.GiveToUser(imagesDirectory, resp.GetState())
					}
				}()
			}

			resp.Paths = append(resp.Paths, path)
			if req.Labels == nil {
				req.Labels = map[string]string{}
			}
			req.Labels[manifest.LabelStreams] = strings.Join(images, ",")
			opts.Stored.Parts["streamer"] = nil

			return next(ctx, opts, resp, req)
		}
	}
}

// deleteFailed deletes what a dump that failed has stored of its images.
func deleteFailed(ctx context.Context, storage cedana_io.Storage, paths []string) {
	for _, path := range paths {
		cedana_io.DeleteFailed(ctx, storage, path)
	}
}

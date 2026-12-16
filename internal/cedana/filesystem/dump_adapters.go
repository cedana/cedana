package filesystem

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/internal/cedana/gpu"
	"github.com/cedana/cedana/pkg/config"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/keys"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/rs/zerolog/log"
	"github.com/spf13/afero"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// A checkpoint holds the memory of its process: its directory is for its owner alone. That is
// root while it is written, then the user of the dumped process (see the CRIU dump handlers).
const DUMP_DIR_PERMS = 0o700

// EnsureDefaultDir makes the default checkpoint directory on first use, private to its
// owner. Any other directory must be there already.
func EnsureDefaultDir(dir string) error {
	if dir != config.Global.Checkpoint.Dir || strings.Contains(dir, "://") {
		return nil
	}
	if err := os.MkdirAll(dir, DUMP_DIR_PERMS); err != nil {
		return status.Errorf(codes.Internal, "failed to create checkpoint dir: %v", err)
	}
	return nil
}

// This adapter uses the provided storage to setup the dump.
// Compresses the dump directory post-dump, based on a compression format:
//   - "none" does not compress the dump directory
//   - "tar" creates a tarball of the dump directory
//   - "gzip" creates a gzipped tarball of the dump directory
//   - "lz4" creates an lz4-compressed tarball of the dump directory
func DumpFilesystem(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		storage := opts.Storage
		dir := req.Dir
		compression := req.Compression

		if compression == "" {
			compression = config.Global.Checkpoint.Compression
		}

		if _, ok := io.SUPPORTED_COMPRESSIONS[compression]; !ok {
			return nil, status.Errorf(codes.Unimplemented, "unsupported compression format '%s'", compression)
		}

		// if compression we use a tmp dir for CRIU and then later on create compressed
		// file with storage, else ask the storage medium for a path
		var cleanup func(bool) error
		var imagesDirectory string

		if !storage.IsRemote() {
			if err := EnsureDefaultDir(req.Dir); err != nil {
				return nil, err
			}
		}

		if (compression != "" && compression != "none") || storage.IsRemote() {
			dir = os.TempDir()
			imagesDirectory = filepath.Join(dir, req.Name)
		} else {
			imagesDirectory, cleanup, err = storage.CreatePath(ctx, req.Dir, req.Name)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "could not get path for checkpoint: %v", err)
			}
			if cleanup != nil {
				defer func() {
					cancel := false
					if err != nil {
						cancel = true
					}
					err = errors.Join(err, cleanup(cancel))
				}()
			}
		}

		async := (req.Async || config.Global.Checkpoint.Async) && storage.IsRemote()

		// Create the directory
		if err := os.Mkdir(imagesDirectory, DUMP_DIR_PERMS); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to create dump dir: %v", err)
		}
		defer func() {
			if err != nil || (storage.IsRemote() && !async) {
				os.RemoveAll(imagesDirectory)
			}
		}()
		err = os.Chmod(imagesDirectory, DUMP_DIR_PERMS) // XXX: Because for some reason mkdir is not applying perms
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

		// Setup dump fs that can be used by future adapters to directly read write/extra files
		// to the dump directory
		opts.DumpFs = afero.NewBasePathFs(afero.NewOsFs(), imagesDirectory)

		// The GPU dump's checksum says which files the plugin hashed itself, and the plugin
		// says which checkpoint it made this one on top of
		gpuDump := &gpu.DumpChecksum{}
		ctx = context.WithValue(ctx, keys.GPU_DUMP_CHECKSUM_CONTEXT_KEY, gpuDump)

		// Loaded before anything is dumped: a key that is missing or unusable fails here,
		// with the process untouched
		var key *manifest.SigningKey
		if path := config.Global.Checkpoint.SigningKey; path != "" {
			if key, err = manifest.LoadSigningKey(path); err != nil {
				return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
			}
		}

		// Signs the checkpoint, once all its files are written (if a signing key is configured)
		sign := func() error {
			if key == nil {
				return nil
			}
			// The job's user owns what its GPU controller wrote. A restore verifies only a
			// checkpoint that nobody but root can change after its signature is checked.
			if err := makeRootOnly(imagesDirectory); err != nil {
				return fmt.Errorf("failed to give checkpoint to root: %w", err)
			}
			checksum, parent := gpuDump.Wait()
			if err := key.Sign(imagesDirectory, req.Name, checksum, parent); err != nil {
				return fmt.Errorf("failed to sign checkpoint: %w", err)
			}
			return nil
		}

		// If remote storage, or compression needs to be done, we do it in CRIU's post-dump hook
		// so that if we fail compression/upload, CRIU can still resume the process (only if leave-running is not set)

		if storage.IsRemote() || (compression != "" && compression != "none") {
			ext, err := io.ExtForCompression(compression)
			if err != nil {
				return nil, err
			}
			path := req.Dir + "/" + req.Name + ".tar" + ext // do not use filepath.Join as it removes a slash (for remote)

			compress := func(ctx context.Context) (err error) {
				// detect FuseFs if dir is not remote and not provided by a plugin
				isFuse, err := isFuseFS(req.Dir, !storage.IsRemote() && !strings.Contains(req.Dir, "://"))
				if err != nil {
					return fmt.Errorf("failed to determine filesystem type: %w", err)
				}

				if err := sign(); err != nil {
					// An async dump has returned by now, and its process may be gone: the
					// images are all that is left of it
					if async {
						return fmt.Errorf("%w (the unsigned images are kept in %s)", err, imagesDirectory)
					}
					os.RemoveAll(imagesDirectory)
					return err
				}

				log.Debug().Str("path", path).Str("compression", compression).Bool("is_fuse", isFuse).Msg("starting compression of dump")

				tarball, err := storage.Create(ctx, path)
				if err != nil {
					return fmt.Errorf("failed to create tarball in storage: %w", err)
				}
				defer func() {
					err = errors.Join(err, tarball.Close())
				}()

				log.Debug().Str("path", path).Str("compression", compression).Msg("creating tarball")

				tarball = profiling.IOCategory(ctx, tarball, "storage", io.Tar, compression)

				err = io.Tar(imagesDirectory, tarball, compression, isFuse)
				if err != nil {
					storage.Delete(ctx, path)
					os.RemoveAll(imagesDirectory)
					return fmt.Errorf("failed to create tarball: %w", err)
				}

				log.Debug().Str("path", path).Str("compression", compression).Msg("created tarball")

				os.RemoveAll(imagesDirectory)
				return nil
			}

			resp.Paths = append(resp.Paths, path)

			// If leave-running is requested, then we do not need to block process for compress/upload, because the process
			// will continue running regardless of the success of the dump/compress/upload. If leave-running is not set,
			// then we need to ensure that the dump is compressed/uploaded in the post-dump hook so that it
			// can be resumed on failure.

			if async {
				defer func() {
					if err != nil {
						return
					}

					// Directly add profiling data here since the compress/upload
					// will happen asynchronously and we cannot hook that into profiling later.
					size := utils.SizeFromPath(imagesDirectory)
					profiling.AddIO(ctx, size)

					// Use a detached context for async upload since the parent request
					// context will be canceled after the dump completes.
					compressCtx := context.WithoutCancel(ctx)

					opts.WG.Go(func() {
						log.Info().Msg("async dump compress/upload started")
						if compressErr := compress(compressCtx); compressErr != nil {
							log.Error().Err(compressErr).Msg("async compress/upload failed")
						} else {
							log.Info().Msg("async dump compress/upload completed")
						}
					})
				}()
			} else {
				if req.GetCriu().GetLeaveRunning() {
					defer func() {
						err = errors.Join(err, compress(ctx))
					}()
				} else {
					callback := &criu_client.NotifyCallback{
						PostDumpFunc: func(ctx context.Context, _ *criu_proto.CriuOpts) (err error) {
							return compress(ctx)
						},
					}
					opts.CRIUCallback.Include(callback)
				}
			}
		} else {
			// Nothing else to do, just set the path and
			// add profiling data manually as no IO could be measured
			defer func() {
				size := utils.SizeFromPath(imagesDirectory)
				profiling.AddIO(ctx, size)
			}()

			// As with compression above: in the post-dump hook, so that a failure to sign still
			// lets CRIU resume the process
			if req.GetCriu().GetLeaveRunning() {
				defer func() {
					if err == nil {
						err = sign()
					}
				}()
			} else {
				opts.CRIUCallback.Include(&criu_client.NotifyCallback{
					PostDumpFunc: func(context.Context, *criu_proto.CriuOpts) error { return sign() },
				})
			}

			// If imagesDirectory was provided by a plugin
			// dump path to be req.Dir + req.Name
			if strings.Contains(req.Dir, "://") {
				resp.Paths = append(resp.Paths, req.Dir+req.Name)
			} else {
				resp.Paths = append(resp.Paths, imagesDirectory)
			}
		}

		return next(ctx, opts, resp, req)
	}
}

func isFuseFS(path string, stat bool) (bool, error) {
	if !stat {
		return false, nil
	}
	var statfs unix.Statfs_t
	if err := unix.Statfs(path, &statfs); err != nil {
		return false, fmt.Errorf("failed to get statfs for %s: %w", path, err)
	}

	// FUSE magic number is 0x65735546
	// https://github.com/torvalds/linux/blob/master/include/uapi/linux/magic.h#L39
	const FUSE_SUPER_MAGIC = 0x65735546
	if statfs.Type == FUSE_SUPER_MAGIC {
		return true, nil
	}

	return false, nil
}

// makeRootOnly gives the checkpoint in dir, and everything in it, to root, writable by root
// alone. A link is given as a link: its target is not touched. The directories above dir are
// whoever set checkpoint.dir's to keep. Without root (a dump without the daemon, by the
// job's own user) the checkpoint is left that user's, writable by that user alone.
func makeRootOnly(dir string) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := os.Lchown(path, os.Geteuid(), os.Getegid()); err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil || info.Mode()&fs.ModeSymlink != 0 || info.Mode().Perm()&0o022 == 0 {
			return err
		}
		return os.Chmod(path, info.Mode().Perm()&^0o022)
	})
}

package filesystem

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/config"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/signing"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/rs/zerolog/log"
	"github.com/spf13/afero"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// A checkpoint holds the memory of its processes: only its owner may read it, who is root while it is
// written and then the user of the processes, or root if it is signed.
const (
	DUMP_DIR_PERMS  = 0o700
	DUMP_FILE_PERMS = 0o600
)

// This adapter uses the provided storage to setup the dump.
// Compresses the dump directory post-dump, based on a compression format:
//   - "none" does not compress the dump directory
//   - "tar" creates a tarball of the dump directory
//   - "gzip" creates a gzipped tarball of the dump directory
//   - "lz4" creates an lz4-compressed tarball of the dump directory
func DumpFilesystem(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		storage := opts.Storage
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

		if (compression != "" && compression != "none") || storage.IsRemote() {
			imagesDirectory = filepath.Join(os.TempDir(), req.Name)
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

		// Loaded before anything is dumped: a key that is missing or unusable fails here,
		// with the process untouched
		var key *signing.SigningKey
		if path := config.Global.Checkpoint.SigningKey; path != "" {
			if key, err = signing.LoadSigningKey(path); err != nil {
				return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
			}
		}

		// Signs the checkpoint, once all its files are written (if a signing key is configured)
		sign := func() error {
			if key == nil {
				return nil
			}
			// What ran as the job's user while it was dumped wrote files as that user. A restore
			// verifies only a checkpoint that nobody but root can change after its signature is
			// checked.
			if err := makeRootOnly(imagesDirectory); err != nil {
				return fmt.Errorf("failed to give checkpoint to root: %w", err)
			}
			if err := key.Sign(imagesDirectory, req.Name, opts.Hasher); err != nil {
				return fmt.Errorf("failed to sign checkpoint: %w", err)
			}
			return nil
		}

		// If remote storage, or compression needs to be done, we do it in CRIU's post-dump hook
		// so that if we fail compression/upload, CRIU can still resume the process (only if leave-running is not set)

		if storage.IsRemote() || (compression != "" && compression != "none") {
			var ext string // not with :=, or what is deferred below would set another err than the one returned
			if ext, err = io.ExtForCompression(compression); err != nil {
				return nil, err
			}
			path := req.Dir + "/" + req.Name + ".tar" + ext // do not use filepath.Join as it removes a slash (for remote)

			compress := func(ctx context.Context) (err error) {
				start := time.Now()
				defer func() { profiling.AddStep(ctx, "storage write", start, io.Moved(storage), err) }()

				// detect FuseFs if dir is not remote and not provided by a plugin
				isFuse, err := isFuseFS(req.Dir, !storage.IsRemote() && !strings.Contains(req.Dir, "://"))
				if err != nil {
					return fmt.Errorf("failed to determine filesystem type: %w", err)
				}

				// An async dump has returned by now: if its process is gone, the images are all that is left of it
				kept := async && !req.GetCriu().GetLeaveRunning()
				defer func() {
					if err != nil && kept {
						err = fmt.Errorf("%w (the images are kept in %s)", err, imagesDirectory)
						return
					}
					os.RemoveAll(imagesDirectory)
				}()

				if err := sign(); err != nil {
					return err
				}

				log.Ctx(ctx).Debug().Str("path", path).Str("compression", compression).Bool("is_fuse", isFuse).Msg("starting compression of dump")

				opts.Stored.Size = utils.SizeFromPath(imagesDirectory)

				tarball, err := storage.Create(ctx, path)
				if err != nil {
					return fmt.Errorf("failed to create tarball in storage: %w", err)
				}

				log.Ctx(ctx).Debug().Str("path", path).Str("compression", compression).Msg("creating tarball")

				tarball = profiling.IOCategory(ctx, tarball, "storage", io.Tar, compression)

				// Remote storage finishes the upload on Close, so what is there of a tarball that failed is deleted after
				err = errors.Join(io.Tar(imagesDirectory, tarball, compression, isFuse), tarball.Close())
				if err != nil {
					io.DeleteFailed(ctx, storage, path)
					return fmt.Errorf("failed to create tarball: %w", err)
				}
				if !storage.IsRemote() && !strings.Contains(req.Dir, "://") && key == nil {
					GiveToUser(ctx, path, resp)
				}

				log.Ctx(ctx).Debug().Str("path", path).Str("compression", compression).Msg("created tarball")

				return nil
			}

			resp.Paths = append(resp.Paths, path)

			// If leave-running is requested, then we do not need to block process for compress/upload, because the process
			// will continue running regardless of the success of the dump/compress/upload. If leave-running is not set,
			// then we need to ensure that the dump is compressed/uploaded in the post-dump hook so that it
			// can be resumed on failure.

			if async {
				opts.Stored.Done = make(chan error, 1)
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
						log.Ctx(ctx).Info().Msg("async dump compress/upload started")
						compressErr := compress(compressCtx)
						if compressErr != nil {
							log.Ctx(ctx).Error().Err(compressErr).Msg("async compress/upload failed")
						} else {
							log.Ctx(ctx).Info().Msg("async dump compress/upload completed")
						}
						opts.Stored.Done <- compressErr
					})
				}()
			} else {
				if req.GetCriu().GetLeaveRunning() {
					defer func() {
						if err == nil { // a failed dump is not stored
							err = compress(ctx)
						}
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
				opts.Stored.Size = size
				if err == nil && key == nil {
					GiveToUser(ctx, imagesDirectory, resp)
				}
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

// GiveToUser gives a checkpoint to the user of its processes, once it is complete: until then root writes
// in it, where that user could put a link in the way. For the same reason a directory goes after what is in
// it. The processes may be gone by now, so if it fails the checkpoint stays, as root's.
func GiveToUser(ctx context.Context, path string, resp *daemon.DumpResp) {
	uids, gids := resp.GetState().GetUIDs(), resp.GetState().GetGIDs()
	if len(uids) == 0 || len(gids) == 0 {
		return
	}
	var paths []string
	err := filepath.WalkDir(path, func(path string, _ fs.DirEntry, err error) error {
		paths = append(paths, path)
		return err
	})
	for _, path := range slices.Backward(paths) {
		err = errors.Join(err, os.Lchown(path, int(uids[0]), int(gids[0])))
	}
	if err != nil {
		log.Ctx(ctx).Error().Err(err).Str("path", path).Msg("failed to give the checkpoint to its user")
		resp.Messages = append(resp.Messages, fmt.Sprintf("Only root can restore %s, as it could not be given to its user: %v", path, err))
	}
}

// GiveAlong gives a file that belongs to a checkpoint to whoever the checkpoint was given to. If it fails,
// the file stays root's, as the checkpoint does then (GiveToUser).
func GiveAlong(ctx context.Context, path, checkpoint string) {
	info, err := os.Lstat(checkpoint)
	if err == nil {
		owner := info.Sys().(*syscall.Stat_t)
		err = os.Lchown(path, int(owner.Uid), int(owner.Gid))
	}
	if err != nil {
		log.Ctx(ctx).Error().Err(err).Str("path", path).Msg("failed to give the file to the checkpoint's user")
	}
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

package filesystem

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/keys"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/rs/zerolog/log"
	"github.com/spf13/afero"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// This adapter decompresses (if required) the dump to a temporary directory for restore.
// Automatically detects the compression format from the file extension.
func RestoreFilesystem(next types.Restore) types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		storage := opts.Storage
		path := req.GetPath()

		var isDir bool
		var imagesDirectory string

		path, cleanup, err := storage.ReadPath(ctx, path)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to ReadPath: %v", err)
		}

		if cleanup != nil {
			defer func() {
				err = errors.Join(err, cleanup())
			}()
		}

		if !storage.IsRemote() {
			stat, err := os.Stat(path)
			if err != nil {
				return nil, status.Errorf(codes.NotFound, "path error: %s", path)
			}
			isDir = stat.IsDir()
		}

		// If not remote storage, and path is directory, we can directly use it for CRIU

		if !storage.IsRemote() && isDir {
			imagesDirectory = path
			// Add profiling data manually as no IO can be measured
			size := utils.SizeFromPath(imagesDirectory)
			profiling.AddIO(ctx, size)
		} else {
			// Create a temporary directory for the restore
			imagesDirectory = filepath.Join(os.TempDir(), fmt.Sprintf("restore-%d", time.Now().UnixNano()))

			if err := os.Mkdir(imagesDirectory, DUMP_DIR_PERMS); err != nil {
				return nil, status.Errorf(codes.Internal, "failed to create restore dir: %v", err)
			}
			err = os.Chmod(imagesDirectory, DUMP_DIR_PERMS) // XXX: Because for some reason mkdir is not applying perms
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to chmod restore dir: %v", err)
			}
			defer os.RemoveAll(imagesDirectory)

			decompress := func(ctx context.Context) (err error) {
				// Detect compression from path
				compression, err := io.CompressionFromExt(path)
				if err != nil {
					return err
				}

				tarball, err := storage.Open(ctx, path)
				if err != nil {
					return fmt.Errorf("failed to open dump file: %v", err)
				}
				defer func() {
					err = errors.Join(err, tarball.Close())
				}()

				log.Debug().Str("path", path).Str("compression", compression).Msg("decompressing tarball")

				tarball = profiling.IOCategory(ctx, tarball, "storage", io.Untar, compression)
				err = io.Untar(tarball, imagesDirectory, compression)
				if err != nil {
					return fmt.Errorf("failed to decompress dump: %v", err)
				}

				log.Debug().Str("path", path).Str("compression", compression).Msg("decompressed tarball")

				return nil
			}

			err = decompress(ctx)
			if err != nil {
				return nil, status.Error(codes.Internal, err.Error())
			}
		}

		// Nothing has read the checkpoint's contents yet
		if mode := config.Global.Checkpoint.Verify; mode == "warn" || mode == "require" {
			// A dump directory belongs to the dumped process's user, who could change a file
			// between the check below and its use, also through a descriptor opened earlier.
			if !rootOnly(imagesDirectory) {
				private, err := os.MkdirTemp("", "restore-verified-")
				if err != nil {
					return nil, status.Errorf(codes.Internal, "failed to create restore dir: %v", err)
				}
				defer os.RemoveAll(private)
				log.Info().Str("path", imagesDirectory).Msg("checkpoint is writable by others than root, verifying and restoring from a private copy")
				if err := os.CopyFS(private, os.DirFS(imagesDirectory)); err != nil {
					return nil, status.Errorf(codes.Internal, "failed to copy checkpoint: %v", err)
				}
				imagesDirectory = private
			}
			signed, err := manifest.Verify(imagesDirectory, config.Global.Checkpoint.TrustedKeys, true)
			if err == nil {
				ctx = context.WithValue(ctx, keys.GPU_EXPECTED_FILES_CONTEXT_KEY, signed.GPUFiles)
				log.Info().Str("name", signed.Name).Str("host", signed.Host).Time("created", signed.Created).Msg("checkpoint signature verified")
			} else if mode == "require" {
				return nil, status.Errorf(codes.PermissionDenied, "refusing to restore: %v", err)
			} else {
				log.Warn().Err(err).Msg("checkpoint failed verification, restoring anyway (checkpoint.verify is \"warn\")")
			}
		} else if mode != "" && mode != "off" {
			return nil, status.Errorf(codes.InvalidArgument, "invalid checkpoint.verify %q (off, warn, require)", mode)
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

		// Setup dump fs that can be used by future adapters to directly read files
		// to the dump directory
		opts.DumpFs = afero.NewBasePathFs(afero.NewOsFs(), imagesDirectory)

		return next(ctx, opts, resp, req)
	}
}

// rootOnly reports whether only root can change the checkpoint in dir: root owns the
// directory, everything in it and every directory above it, and none is writable by others
// (a sticky directory above it, like /tmp, is fine).
func rootOnly(dir string) bool {
	private := func(info fs.FileInfo, sticky bool) bool {
		stat, ok := info.Sys().(*syscall.Stat_t)
		writable := info.Mode().Perm()&0o022 != 0 && info.Mode()&fs.ModeSymlink == 0
		return ok && stat.Uid == 0 && (!writable || sticky && info.Mode()&fs.ModeSticky != 0)
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	for parent := filepath.Dir(dir); ; parent = filepath.Dir(parent) {
		if info, err := os.Lstat(parent); err != nil || !info.IsDir() || !private(info, true) {
			return false
		}
		if parent == "/" {
			break
		}
	}
	return filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if info, err := d.Info(); err != nil || !private(info, false) {
			return errors.Join(err, fs.ErrPermission)
		}
		return nil
	}) == nil
}

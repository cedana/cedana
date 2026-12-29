package filesystem

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/signing"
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
		var opened *os.File // what is at the path
		var extracted bool  // from an archive, to a temporary directory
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
			opened, isDir, err = OpenForRestore(path, req)
			if err != nil {
				return nil, err
			}
			defer opened.Close()
		}

		// If not remote storage, and path is directory, we can directly use it for CRIU

		if !storage.IsRemote() && isDir {
			imagesDirectory = path
			// Add profiling data manually as no IO can be measured
			size := utils.SizeFromPath(imagesDirectory)
			profiling.AddIO(ctx, size)
		} else {
			// Create a temporary directory for the restore
			extracted = true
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
				start := time.Now()
				defer func() { profiling.AddStep(ctx, "storage read", start, io.Moved(storage), err) }()

				// Detect compression from path
				compression, err := io.CompressionFromExt(path)
				if err != nil {
					return err
				}

				from := path
				if opened != nil && !strings.Contains(req.Path, "://") { // a storage plugin finds it by its name
					from = PathOf(opened, path)
				}
				tarball, err := storage.Open(ctx, from)
				if err != nil {
					return fmt.Errorf("failed to open dump file: %v", err)
				}
				defer func() {
					err = errors.Join(err, tarball.Close())
				}()

				log.Ctx(ctx).Debug().Str("path", path).Str("compression", compression).Msg("decompressing tarball")

				tarball = profiling.IOCategory(ctx, tarball, "storage", io.Untar, compression)
				err = io.Untar(tarball, imagesDirectory, compression)
				if err != nil {
					return fmt.Errorf("failed to decompress dump: %v", err)
				}

				log.Ctx(ctx).Debug().Str("path", path).Str("compression", compression).Msg("decompressed tarball")

				return nil
			}

			err = decompress(ctx)
			if err != nil {
				return nil, status.Error(codes.Internal, err.Error())
			}
		}

		// Nothing has read the checkpoint's contents yet
		if mode := config.Global.Checkpoint.Signing; mode == "warn" || mode == "require" {
			// Whoever else can write to the checkpoint could change a file between its check
			// and its use. A signed dump leaves it root's (makeRootOnly); one extracted above
			// is as its archive had it, in a directory of the daemon's own.
			var signed *signing.Manifest
			var err error
			if extracted {
				err = makeRootOnly(imagesDirectory)
			}
			if err == nil && !rootOnly(imagesDirectory) {
				err = fmt.Errorf("checkpoint %s is not a directory only root can change", imagesDirectory)
			}
			if err == nil {
				// A checkpoint made on top of others is restored on top of them, where they were
				// dumped: those are verified as well
				signed, err = signing.VerifyChain(imagesDirectory, config.Global.Checkpoint.TrustedKeys, opts.Hasher, rootOnly)
			}
			if err == nil {
				if signed.Proof != "" {
					opts.Hasher.Expect(signed.Proof)
				}
				log.Ctx(ctx).Info().Str("name", signed.Name).Str("host", signed.Host).Time("created", signed.Created).Msg("checkpoint signature verified")
			} else if mode == "require" {
				return nil, status.Errorf(codes.PermissionDenied, "refusing to restore: %v", err)
			} else {
				log.Ctx(ctx).Warn().Err(err).Msg("checkpoint failed verification, restoring anyway (checkpoint.signing is \"warn\")")
			}
		} else if mode != "" && mode != "off" {
			return nil, status.Errorf(codes.InvalidArgument, "invalid checkpoint.signing %q (off, warn, require)", mode)
		}

		dir := opened
		if extracted {
			dir, err = os.Open(imagesDirectory)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to open dump dir: %v", err)
			}
			defer dir.Close()
		}

		if req.GetCriu() == nil {
			req.Criu = &criu_proto.CriuOpts{}
		}

		req.Criu.ImagesDir = proto.String(imagesDirectory)
		req.Criu.ImagesDirFd = proto.Int32(int32(dir.Fd()))

		// Setup dump fs that can be used by future adapters to directly read files
		// to the dump directory
		opts.DumpFs = afero.NewBasePathFs(afero.NewOsFs(), PathOf(dir, imagesDirectory))

		return next(ctx, opts, resp, req)
	}
}

// OpenForRestore opens the checkpoint at a local path.
//
// SECURITY: a user's process is not restored as root (restoreAsOwner). In a directory of theirs, a checkpoint of
// that user can have taken the place of the one of root's that was at the path when that was decided, and can
// still do so. So it is refused here, and read from here on by PathOf what was opened.
func OpenForRestore(path string, req *daemon.RestoreReq) (checkpoint *os.File, isDir bool, err error) {
	checkpoint, err = OpenOwned(path, 0)
	if err != nil {
		return nil, false, status.Errorf(codes.NotFound, "path error: %v", err)
	}
	info, err := checkpoint.Stat()
	if err != nil {
		checkpoint.Close()
		return nil, false, status.Error(codes.Internal, err.Error())
	}
	uid := info.Sys().(*syscall.Stat_t).Uid
	if uid != 0 && utils.IsRootUser() && req.Type == "process" && !strings.Contains(req.Path, "://") {
		checkpoint.Close()
		return nil, false, status.Errorf(codes.PermissionDenied, "refusing to restore %s as root: it became UID %d's", path, uid)
	}
	return checkpoint, info.IsDir(), nil
}

// PathOf is a path of an open checkpoint that leads to it whatever is put at its own. A storage plugin's keeps
// its own, which only the plugin knows.
func PathOf(checkpoint *os.File, path string) string {
	if strings.Contains(path, "://") {
		return path
	}
	return fmt.Sprintf("/proc/self/fd/%d", checkpoint.Fd())
}

// rootOnly reports whether only root can change the checkpoint in dir: the directory (see
// signing.RootOnly) and everything in it. A link in it is judged by signing.Verify.
func rootOnly(dir string) bool {
	if !signing.RootOnly(dir) {
		return false
	}
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		writable := info.Mode().Perm()&0o022 != 0 && info.Mode()&fs.ModeSymlink == 0
		if !ok || !signing.OwnUser(stat.Uid) || writable {
			return fs.ErrPermission
		}
		return nil
	}) == nil
}

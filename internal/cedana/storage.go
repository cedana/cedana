package cedana

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"buf.build/gen/go/cedana/cedana/grpc/go/daemon/daemongrpc"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/internal/cedana/filesystem"
	"github.com/cedana/cedana/pkg/features"
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/manifest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const READ_PATH_CHUNK_SIZE = 1 << 20 // 1 MiB

// DeletePath deletes a checkpoint (an archive, or a directory with its contents)
// from a storage plugin or the local filesystem.
func (s *Server) DeletePath(ctx context.Context, req *daemon.DeletePathReq) (*daemon.DeletePathResp, error) {
	checkpointPath := req.GetPath()
	if checkpointPath == "" {
		return nil, status.Errorf(codes.InvalidArgument, "Path must be provided")
	}
	if !strings.Contains(checkpointPath, "://") {
		if err := checkLocalCheckpoint(checkpointPath); err != nil {
			return nil, err
		}
	}
	storage, err := storageForPath(ctx, checkpointPath)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}

	// The manifest goes first: without it what is left is known to be incomplete.
	manifestPath := manifest.Path(checkpointPath)
	if err := storage.Delete(ctx, manifestPath); err != nil {
		if file, openErr := storage.Open(ctx, manifestPath); openErr == nil {
			file.Close()
			return nil, status.Errorf(codes.Internal, "failed to delete %s: %v", manifestPath, err)
		}
	}

	err = storage.Delete(ctx, checkpointPath)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &daemon.DeletePathResp{}, nil
}

// checkLocalCheckpoint verifies that a local path is a checkpoint the daemon may
// delete: an absolute path to a checkpoint tarball, or to a dump directory (one
// holding CRIU images, or image streamer shards). Anything else is refused, so a
// request cannot remove arbitrary files as root.
func checkLocalCheckpoint(path string) error {
	cleaned := filepath.Clean(path)
	if !filepath.IsAbs(cleaned) || cleaned == "/" {
		return status.Errorf(codes.InvalidArgument, "Path must be an absolute path to a checkpoint")
	}
	info, err := os.Stat(cleaned)
	if err != nil {
		return status.Errorf(codes.NotFound, "failed to stat %s: %v", path, err)
	}
	if !info.IsDir() {
		if _, ok := cedana_io.TarCompressionFromPath(cleaned); !ok {
			return status.Errorf(codes.InvalidArgument, "%s is not a checkpoint tarball", path)
		}
		return nil
	}
	if _, err := os.Stat(filepath.Join(cleaned, "inventory.img")); err == nil {
		return nil
	}
	// Streamer shards carry the compression extension (img-0, img-0.lz4, ...).
	// Checked by literal name, as the directory itself may contain glob characters.
	for compression := range cedana_io.SUPPORTED_COMPRESSIONS {
		ext, err := cedana_io.ExtForCompression(compression)
		if err != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(cleaned, "img-0"+ext)); err == nil {
			return nil
		}
	}
	return status.Errorf(codes.InvalidArgument, "%s is not a checkpoint directory", path)
}

// ListPath lists the entries of a path. For a checkpoint tarball these are the
// archive's members, for a directory its children, otherwise the file itself.
func (s *Server) ListPath(ctx context.Context, req *daemon.ListPathReq) (*daemon.ListPathResp, error) {
	path := req.GetPath()
	if path == "" {
		return nil, status.Errorf(codes.InvalidArgument, "Path must be provided")
	}
	storage, err := storageForPath(ctx, path)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}

	resp := &daemon.ListPathResp{}

	if compression, ok := cedana_io.TarCompressionFromPath(path); ok {
		file, err := storage.Open(ctx, path)
		if err != nil {
			return nil, status.Errorf(codes.NotFound, "failed to open %s: %v", path, err)
		}
		defer file.Close()

		entries, err := cedana_io.ListTar(file, compression)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to list %s: %v", path, err)
		}
		for _, entry := range entries {
			resp.Entries = append(resp.Entries, &daemon.PathEntry{
				Name:    entry.Name,
				Size:    entry.Size,
				ModTime: entry.ModTime.UnixMilli(),
				IsDir:   entry.IsDir,
			})
		}
		return resp, nil
	}

	isDir, err := storage.IsDir(ctx, path)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "failed to stat %s: %v", path, err)
	}
	if !isDir {
		resp.Entries = append(resp.Entries, &daemon.PathEntry{Name: filepath.Base(path)})
		return resp, nil
	}

	names, err := storage.ReadDir(ctx, path)
	if errors.Is(err, errors.ErrUnsupported) {
		return nil, status.Errorf(codes.Unimplemented, "failed to read %s: %v", path, err)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to read %s: %v", path, err)
	}
	_, local := storage.(*filesystem.Storage)
	for _, name := range names {
		entry := &daemon.PathEntry{Name: filepath.Base(name)}
		if local {
			// Only the local filesystem gives us sizes cheaply
			if info, err := os.Stat(filepath.Join(path, name)); err == nil {
				entry.Size = info.Size()
				entry.ModTime = info.ModTime().UnixMilli()
				entry.IsDir = info.IsDir()
			}
		}
		resp.Entries = append(resp.Entries, entry)
	}
	return resp, nil
}

// ReadPath streams the contents of a path, or of an entry inside it (an archive
// member for a checkpoint tarball, a child for a directory).
func (s *Server) ReadPath(req *daemon.ReadPathReq, stream daemongrpc.Daemon_ReadPathServer) error {
	ctx := stream.Context()
	path := req.GetPath()
	entry := req.GetEntry()
	if path == "" {
		return status.Errorf(codes.InvalidArgument, "Path must be provided")
	}
	if strings.Contains(entry, "..") || filepath.IsAbs(entry) {
		return status.Errorf(codes.InvalidArgument, "Entry must be relative to the path")
	}
	storage, err := storageForPath(ctx, path)
	if err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}

	var reader io.Reader
	compression, isTar := cedana_io.TarCompressionFromPath(path)
	if isTar && entry != "" {
		file, err := storage.Open(ctx, path)
		if err != nil {
			return status.Errorf(missing(err, codes.Unavailable), "failed to open %s: %v", path, err)
		}
		defer file.Close()
		reader, err = cedana_io.OpenTarEntry(file, compression, entry)
		if err != nil {
			return status.Errorf(missing(err, codes.Internal), "failed to open %s in %s: %v", entry, path, err)
		}
	} else {
		if entry != "" {
			path = path + "/" + entry // do not use filepath.Join as it removes a slash (for remote)
		}
		file, err := storage.Open(ctx, path)
		if err != nil {
			return status.Errorf(missing(err, codes.Unavailable), "failed to open %s: %v", path, err)
		}
		defer file.Close()
		reader = file
	}

	buf := make([]byte, READ_PATH_CHUNK_SIZE)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			if err := stream.Send(&daemon.ReadPathResp{Data: buf[:n]}); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return status.Errorf(missing(err, codes.Internal), "failed to read %s: %v", path, err)
		}
	}
}

// missing is NotFound for a path that is not there, which storage says with fs.ErrNotExist (a
// remote file may only say so once read), and otherwise code: a failed read is not a missing file.
func missing(err error, code codes.Code) codes.Code {
	if errors.Is(err, fs.ErrNotExist) {
		return codes.NotFound
	}
	return code
}

// storageForPath returns the storage plugin for a `scheme://` path, or the
// local filesystem storage for any other path.
func storageForPath(ctx context.Context, path string) (cedana_io.Storage, error) {
	if !strings.Contains(path, "://") {
		return &filesystem.Storage{}, nil
	}
	pluginName := fmt.Sprintf("storage/%s", strings.Split(path, "://")[0])
	var storage cedana_io.Storage
	err := features.Storage.IfAvailable(func(name string, newPluginStorage func(context.Context) (cedana_io.Storage, error)) error {
		if newPluginStorage == nil {
			return fmt.Errorf("plugin '%s' does not implement '%s'", name, features.Storage)
		}
		var err error
		storage, err = newPluginStorage(ctx)
		return err
	}, pluginName)
	if err != nil {
		return nil, err
	}
	if storage == nil {
		return nil, fmt.Errorf("plugin '%s' is not available", pluginName)
	}
	return storage, nil
}

// Compatibility says whether this machine can restore the dump at the path, by the same check a
// restore makes.
func (s *Server) Compatibility(ctx context.Context, req *daemon.CompatibilityReq) (*daemon.CompatibilityResp, error) {
	storage, err := storageForPath(ctx, req.GetPath())
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	m, err := manifest.Read(ctx, storage, req.GetPath())
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "no manifest for %s: %v", req.GetPath(), err)
	}
	installed, err := s.plugins.List(false)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	blocks, warnings := manifest.Check(m, manifest.Machine(installed))
	return &daemon.CompatibilityResp{Blocks: blocks, Warnings: warnings}, nil
}

// Deprecate marks the dump at the path as deprecated.
func (s *Server) Deprecate(ctx context.Context, req *daemon.DeprecateReq) (*daemon.DeprecateResp, error) {
	storage, err := storageForPath(ctx, req.GetPath())
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	if err := manifest.Deprecate(ctx, storage, req.GetPath(), req.GetBy()); err != nil {
		return nil, status.Errorf(codes.Internal, "deprecate %s: %v", req.GetPath(), err)
	}
	return &daemon.DeprecateResp{}, nil
}

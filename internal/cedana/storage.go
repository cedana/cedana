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
	"syscall"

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
		if req.GetKeepManifest() {
			if done, err := deletedBefore(ctx, checkpointPath); done {
				return &daemon.DeletePathResp{}, err
			}
		}
		var err error
		if checkpointPath, err = checkLocalCheckpoint(checkpointPath); err != nil {
			// Gone already but for its manifest, which would have it listed again
			if left := manifest.Path(checkpointPath); status.Code(err) == codes.NotFound && isManifest(left) {
				os.Remove(left)
			}
			return nil, err
		}
	}
	storage, err := storageForPath(ctx, checkpointPath)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}

	if req.GetKeepManifest() {
		// Marked first: a mark with data left behind is only disk, data under an unmarked
		// manifest would be restored from.
		if err := manifest.MarkDeleted(ctx, storage, checkpointPath); err != nil {
			file, openErr := storage.Open(ctx, manifest.Path(checkpointPath))
			if openErr != nil {
				return nil, status.Errorf(codes.NotFound, "no manifest for %s", checkpointPath)
			}
			file.Close()
			return nil, status.Errorf(codes.Internal, "mark %s deleted: %v", checkpointPath, err)
		}
		if err := storage.Delete(ctx, checkpointPath); err != nil {
			if file, openErr := storage.Open(ctx, checkpointPath); openErr == nil {
				file.Close()
				return nil, status.Error(codes.Internal, err.Error())
			}
		}
		return &daemon.DeletePathResp{}, nil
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
// list, read or delete: an absolute path to a checkpoint tarball, or to a dump directory (one
// holding CRIU images, or image streamer shards). Anything else is refused, so a
// request cannot read or remove arbitrary files as root.
//
// It returns the path that was checked, which is the one to use from then on: the kernel
// resolves "link/.." through the link, to somewhere else than the cleaned path.
// deletedBefore is whether a local dump was marked deleted already, which a second delete finishes: a
// restore writing into it as it went can leave its directory behind, empty.
func deletedBefore(ctx context.Context, path string) (bool, error) {
	cleaned := filepath.Clean(path)
	if !filepath.IsAbs(cleaned) || cleaned == "/" {
		return false, nil
	}
	storage, err := storageForPath(ctx, cleaned)
	if err != nil {
		return false, nil
	}
	if m, err := manifest.Read(ctx, storage, cleaned); err != nil || m.GetDeletedAt() == 0 {
		return false, nil
	}
	if err := os.Remove(cleaned); err != nil && !os.IsNotExist(err) {
		return true, status.Errorf(codes.Internal, "%s was deleted, but not all of it: %v", path, err)
	}
	return true, nil
}

func checkLocalCheckpoint(path string) (string, error) {
	cleaned := filepath.Clean(path)
	return cleaned, checkCleanCheckpoint(path, cleaned)
}

func checkCleanCheckpoint(path, cleaned string) error {
	if !filepath.IsAbs(cleaned) || cleaned == "/" {
		return status.Errorf(codes.InvalidArgument, "Path must be an absolute path to a checkpoint")
	}
	// Not followed if a link: one named like a tarball could point at any file
	info, err := os.Lstat(cleaned)
	if err != nil {
		return status.Errorf(missing(err, codes.Unavailable), "failed to stat %s: %v", path, err)
	}
	if !info.IsDir() {
		if _, ok := cedana_io.TarCompressionFromPath(cleaned); !ok || !info.Mode().IsRegular() {
			return status.Errorf(codes.InvalidArgument, "%s is not a checkpoint tarball", path)
		}
		return nil
	}
	if !isDumpDir(func(name string) error { _, err := os.Stat(filepath.Join(cleaned, name)); return err }) {
		return status.Errorf(codes.InvalidArgument, "%s is not a checkpoint directory", path)
	}
	return nil
}

// isManifest reports whether a local path is a dump's manifest: a regular file named like one, and
// not a link, which could point at any file.
func isManifest(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && strings.HasSuffix(path, manifest.Suffix)
}

// isDumpDir reports whether a directory holds CRIU images or image streamer shards. stat
// looks a name up in it.
func isDumpDir(stat func(name string) error) bool {
	if stat("inventory.img") == nil {
		return true
	}
	// Streamer shards carry the compression extension (img-0, img-0.lz4, ...).
	// Checked by literal name, as the directory itself may contain glob characters.
	for compression := range cedana_io.SUPPORTED_COMPRESSIONS {
		ext, err := cedana_io.ExtForCompression(compression)
		if err == nil && stat("img-0"+ext) == nil {
			return true
		}
	}
	return false
}

// ListPath lists the entries of a path. For a checkpoint tarball these are the
// archive's members, for a directory its children, otherwise the file itself. A local directory
// that is not a checkpoint shows only the manifests in it.
func (s *Server) ListPath(ctx context.Context, req *daemon.ListPathReq) (*daemon.ListPathResp, error) {
	path := req.GetPath()
	if path == "" {
		return nil, status.Errorf(codes.InvalidArgument, "Path must be provided")
	}
	manifestsOnly := false
	if !strings.Contains(path, "://") {
		checked, err := checkLocalCheckpoint(path)
		if status.Code(err) == codes.InvalidArgument && filepath.IsAbs(checked) {
			// Not a checkpoint. It may be a directory of them, or a link to one, of which only the
			// manifests are listed: the names of other files are not the daemon's to tell.
			info, statErr := os.Stat(checked)
			manifestsOnly = statErr == nil && info.IsDir()
		}
		if err != nil && !manifestsOnly {
			return nil, err
		}
		path = checked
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
		if manifestsOnly && !isManifest(filepath.Join(path, name)) {
			continue
		}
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
	local := !strings.Contains(path, "://")
	if local {
		if cleaned := filepath.Clean(path); filepath.IsAbs(cleaned) && isManifest(cleaned) {
			path = cleaned
		} else {
			var err error
			if path, err = checkLocalCheckpoint(path); err != nil {
				return err
			}
		}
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
	} else if local && entry != "" {
		// The dump directory belongs to the dumped process's user, so a symlink in it
		// must not lead the daemon (root) to a file outside it.
		root, err := os.OpenRoot(path)
		if err != nil {
			return status.Errorf(codes.NotFound, "failed to open %s: %v", path, err)
		}
		defer root.Close()
		// The directory now open is the one read from: if a link was put on the way to it
		// since the check above, it is some other directory, and must be a checkpoint too
		if !isDumpDir(func(name string) error { _, err := root.Stat(name); return err }) {
			return status.Errorf(codes.InvalidArgument, "%s is not a checkpoint directory", path)
		}
		file, err := root.Open(entry)
		if err != nil {
			return status.Errorf(codes.NotFound, "failed to open %s in %s: %v", entry, path, err)
		}
		defer file.Close()
		reader = file
	} else {
		if entry != "" {
			path = path + "/" + entry // do not use filepath.Join as it removes a slash (for remote)
		}
		var file io.ReadCloser
		if local {
			// The check above saw a regular file; a link swapped in since is not followed
			file, err = os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		} else {
			file, err = storage.Open(ctx, path)
		}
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
	blocks, warnings := manifest.Check(m, manifest.Machine(installed), partRules)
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

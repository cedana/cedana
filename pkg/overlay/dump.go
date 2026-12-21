package overlay

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	runc_proto "buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/runc"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/spf13/afero"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

const (
	defaultBatchSize  = 1000
	defaultChunkSize  = 1 << 20 // 1 MiB
	hardlinkEntryType = "hardlink"
)

// DumpOpts configures DumpUpperDir.
type DumpOpts struct {
	// SkipMounts lists container-relative paths (e.g. "/tmp", "dev/shm") to skip.
	SkipMounts []string
	// MaxBytes caps total regular-file bytes archived; 0 means unlimited.
	MaxBytes uint64
	// BatchSize is the maximum number of entries per rw-layer-%d.img file (default 1000).
	BatchSize int
	// ChunkSize is the file content streaming chunk size in bytes (default 1 MiB).
	ChunkSize int
	// RefuseTrustedOpaque fails the dump when any upperdir directory exposes a visible
	// trusted.overlay.opaque xattr (requires CAP_SYS_ADMIN to read trusted.*; pair with
	// CheckKernelOverlayOpaque for unprivileged fail-closed checks).
	RefuseTrustedOpaque bool
}

// ErrOverlayTooLarge is returned when upperDir exceeds DumpOpts.MaxBytes.
var ErrOverlayTooLarge = errors.New("overlay upperdir exceeds maximum allowed size")

// ErrTrustedOpaqueDir is returned when a kernel-overlay upperdir contains (or cannot
// be verified free of) trusted.overlay.opaque markers that unprivileged restore cannot set.
var ErrTrustedOpaqueDir = errors.New("kernel overlay upperdir has unverifiable or unrestorable trusted.overlay.opaque directory")

// CheckKernelOverlayOpaque verifies that upperDir does not contain trusted.overlay.opaque
// directories (which unprivileged job-UID restore cannot recreate on kernel overlayfs
// without userxattr). When hasCapSysAdmin is false, the kernel hides trusted.* xattrs
// from listxattr, so any non-skipped subdirectory is refused fail-closed.
func CheckKernelOverlayOpaque(upperDir string, skipMounts []string, hasCapSysAdmin bool) error {
	return walkUpperDir(context.Background(), upperDir, skipMounts, func(path, rel string, st *syscall.Stat_t) error {
		if (st.Mode & syscall.S_IFMT) != syscall.S_IFDIR {
			return nil
		}
		if !hasCapSysAdmin {
			return fmt.Errorf("%w: directory %q cannot be checked without CAP_SYS_ADMIN", ErrTrustedOpaqueDir, rel)
		}
		if xattrs := readXattrsBase64(path); xattrs["trusted.overlay.opaque"] != "" {
			return fmt.Errorf("%w: directory %q carries trusted.overlay.opaque", ErrTrustedOpaqueDir, rel)
		}
		return nil
	})
}

// createPrivateDumpFile creates a checkpoint file with mode 0600 on local filesystems so
// upper-layer plaintext contents are never world-readable under a 0022 umask. Streaming
// filesystems do not implement OpenFile and fall back to Create.
func createPrivateDumpFile(dump afero.Fs, name string) (afero.File, error) {
	f, err := dump.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err == nil {
		// Narrow mode in case an existing file was truncated with wider permissions.
		_ = dump.Chmod(name, 0o600)
		return f, nil
	}
	if strings.Contains(err.Error(), "not implemented") || errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.ENOSYS) {
		f, cerr := dump.Create(name)
		if cerr != nil {
			return nil, cerr
		}
		_ = dump.Chmod(name, 0o600)
		return f, nil
	}
	return nil, err
}

type inodeKey struct {
	dev uint64
	ino uint64
}

func normalizeSkipMounts(skips []string) []string {
	out := make([]string, 0, len(skips))
	for _, s := range skips {
		c := strings.TrimPrefix(filepath.Clean("/"+s), "/")
		if c != "" && c != "." {
			out = append(out, c)
		}
	}
	return out
}

func shouldSkipRel(rel string, skips []string) bool {
	for _, s := range skips {
		if rel == s || strings.HasPrefix(rel, s+"/") {
			return true
		}
	}
	return false
}

// walkUpperDir traverses upperDir without crossing filesystem device boundaries or
// entering skipMounts, invoking fn for every surviving entry (excluding upperDir itself).
func walkUpperDir(
	ctx context.Context,
	upperDir string,
	skipMounts []string,
	fn func(path, rel string, st *syscall.Stat_t) error,
) error {
	var rootSt syscall.Stat_t
	if err := syscall.Lstat(upperDir, &rootSt); err != nil {
		return fmt.Errorf("stat upperdir %s: %w", upperDir, err)
	}
	skips := normalizeSkipMounts(skipMounts)
	return filepath.WalkDir(upperDir, func(path string, d fs.DirEntry, walkErr error) error {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if path == upperDir {
			return nil
		}
		rel, err := filepath.Rel(upperDir, path)
		if err != nil {
			return err
		}
		if shouldSkipRel(rel, skips) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		var st syscall.Stat_t
		if err := syscall.Lstat(path, &st); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if st.Dev != rootSt.Dev {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		return fn(path, rel, &st)
	})
}

// UpperDirContentSize returns the total regular-file bytes under upperDir without
// crossing filesystem device boundaries and counting hard-linked inodes once.
func UpperDirContentSize(upperDir string, skipMounts []string) (uint64, error) {
	seen := make(map[inodeKey]struct{})
	var total uint64
	err := walkUpperDir(context.Background(), upperDir, skipMounts, func(_, _ string, st *syscall.Stat_t) error {
		if (st.Mode & syscall.S_IFMT) == syscall.S_IFREG {
			k := inodeKey{dev: uint64(st.Dev), ino: st.Ino}
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				if st.Size > 0 {
					total += uint64(st.Size)
				}
			}
		}
		return nil
	})
	return total, err
}

// DumpUpperDir archives every filesystem entry under upperDir (without crossing
// device boundaries) into rw-layer-%d.img batches and rw-layer.manifest on dump,
// using the shared runc_proto.RWFile wire format consumed by RestoreToUpperDirWithOpts.
// Returns total regular-file bytes written.
func DumpUpperDir(ctx context.Context, dump afero.Fs, upperDir string, opts DumpOpts) (uint64, error) {
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = defaultBatchSize
	}
	chunkSize := opts.ChunkSize
	if chunkSize <= 0 {
		chunkSize = defaultChunkSize
	}

	var (
		batchIdx   int
		batchCount int
		inBatch    int
		curFile    afero.File
		curWriter  *bufio.Writer
		totalBytes uint64
		chunkBuf   = make([]byte, chunkSize)
		seenInodes = make(map[inodeKey]string)
	)

	closeBatch := func() error {
		if curFile == nil {
			return nil
		}
		err1 := curWriter.Flush()
		err2 := curFile.Close()
		curFile = nil
		curWriter = nil
		return errors.Join(err1, err2)
	}
	defer func() {
		_ = closeBatch()
	}()

	ensureBatch := func() error {
		if curFile != nil && inBatch < batchSize {
			return nil
		}
		if err := closeBatch(); err != nil {
			return err
		}
		name := fmt.Sprintf(DumpRWLayerBatchFormatter, batchIdx)
		f, err := createPrivateDumpFile(dump, name)
		if err != nil {
			return fmt.Errorf("create %s: %w", name, err)
		}
		curFile = f
		curWriter = bufio.NewWriterSize(f, 256<<10)
		batchIdx++
		batchCount++
		inBatch = 0
		return nil
	}

	err := walkUpperDir(ctx, upperDir, opts.SkipMounts, func(path, rel string, st *syscall.Stat_t) error {
		fileType := st.Mode & syscall.S_IFMT
		if fileType == syscall.S_IFSOCK {
			return nil
		}
		var (
			hardlinkTarget string
			isHardlink     bool
		)
		if fileType == syscall.S_IFREG {
			k := inodeKey{dev: uint64(st.Dev), ino: st.Ino}
			if prev, ok := seenInodes[k]; ok {
				hardlinkTarget = prev
				isHardlink = true
			} else {
				if st.Size > 0 && opts.MaxBytes > 0 && totalBytes+uint64(st.Size) > opts.MaxBytes {
					return fmt.Errorf("%w: %d bytes exceeds limit %d", ErrOverlayTooLarge, totalBytes+uint64(st.Size), opts.MaxBytes)
				}
				seenInodes[k] = rel
			}
		}

		if err := ensureBatch(); err != nil {
			return err
		}

		xattrs := readXattrsBase64(path)
		if opts.RefuseTrustedOpaque && fileType == syscall.S_IFDIR && xattrs["trusted.overlay.opaque"] != "" {
			return fmt.Errorf("%w: directory %q carries trusted.overlay.opaque", ErrTrustedOpaqueDir, rel)
		}
		mtime := uint64(st.Mtim.Nano())
		entry := &runc_proto.RWFile{
			Path:   rel,
			Mode:   st.Mode,
			Uid:    st.Uid,
			Gid:    st.Gid,
			Mtime:  mtime,
			Xattrs: xattrs,
		}

		switch fileType {
		case syscall.S_IFLNK:
			target, err := os.Readlink(path)
			if err != nil {
				return fmt.Errorf("readlink %s: %w", path, err)
			}
			entry.SymlinkTarget = target
		case syscall.S_IFCHR, syscall.S_IFBLK:
			entry.DevMajor = unix.Major(uint64(st.Rdev))
			entry.DevMinor = unix.Minor(uint64(st.Rdev))
		case syscall.S_IFREG:
			if isHardlink {
				entry.Type = hardlinkEntryType
				entry.SymlinkTarget = hardlinkTarget
			}
		}

		if err := writeDelimitedProto(curWriter, entry); err != nil {
			return fmt.Errorf("write metadata for %s: %w", rel, err)
		}

		if fileType == syscall.S_IFREG {
			if isHardlink {
				// Emit an empty terminator chunk so S_IFREG message framing stays uniform.
				if err := writeDelimitedProto(curWriter, &runc_proto.RWFile{}); err != nil {
					return fmt.Errorf("write hardlink terminator for %s: %w", rel, err)
				}
			} else {
				written, err := streamRegularFile(curWriter, path, chunkBuf, opts.MaxBytes, totalBytes)
				if err != nil {
					return fmt.Errorf("stream %s: %w", rel, err)
				}
				totalBytes += written
			}
		}

		inBatch++
		return nil
	})
	if err != nil {
		return totalBytes, err
	}
	if err := closeBatch(); err != nil {
		return totalBytes, err
	}

	manifestBytes, err := json.Marshal(map[string]any{
		"total_batches": batchCount,
	})
	if err != nil {
		return totalBytes, err
	}
	mf, err := createPrivateDumpFile(dump, DumpRWLayerManifestKey)
	if err != nil {
		return totalBytes, fmt.Errorf("create %s: %w", DumpRWLayerManifestKey, err)
	}
	mfWrapped := profiling.IORedundantComponent(ctx, mf, DumpRWLayerManifestKey)
	_, wErr := mfWrapped.Write(manifestBytes)
	cErr := mfWrapped.Close()
	if err := errors.Join(wErr, cErr); err != nil {
		return totalBytes, fmt.Errorf("write %s: %w", DumpRWLayerManifestKey, err)
	}
	return totalBytes, nil
}

func streamRegularFile(w *bufio.Writer, path string, buf []byte, maxBytes, already uint64) (uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	var written uint64
	for {
		n, rErr := f.Read(buf)
		if n > 0 {
			if maxBytes > 0 && already+written+uint64(n) > maxBytes {
				return written, fmt.Errorf("%w: %d bytes exceeds limit %d", ErrOverlayTooLarge, already+written+uint64(n), maxBytes)
			}
			chunk := &runc_proto.RWFile{
				Content: [][]byte{buf[:n]},
			}
			if err := writeDelimitedProto(w, chunk); err != nil {
				return written, err
			}
			written += uint64(n)
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			return written, rErr
		}
	}
	// Terminating empty chunk signals end of file content to writeFileContent.
	if err := writeDelimitedProto(w, &runc_proto.RWFile{}); err != nil {
		return written, err
	}
	return written, nil
}

func writeDelimitedProto(w *bufio.Writer, msg proto.Message) error {
	b, err := proto.Marshal(msg)
	if err != nil {
		return err
	}
	if err := binary.Write(w, binary.LittleEndian, uint32(len(b))); err != nil {
		return err
	}
	if len(b) > 0 {
		if _, err := w.Write(b); err != nil {
			return err
		}
	}
	return nil
}

func readXattrsBase64(path string) map[string]string {
	sz, err := unix.Llistxattr(path, nil)
	if err != nil || sz <= 0 {
		return nil
	}
	namesBuf := make([]byte, sz)
	sz, err = unix.Llistxattr(path, namesBuf)
	if err != nil || sz <= 0 {
		return nil
	}
	out := make(map[string]string)
	for _, rawName := range strings.Split(string(namesBuf[:sz]), "\x00") {
		if rawName == "" {
			continue
		}
		vsz, err := unix.Lgetxattr(path, rawName, nil)
		if err != nil || vsz < 0 {
			continue
		}
		valBuf := make([]byte, vsz)
		if vsz > 0 {
			vsz, err = unix.Lgetxattr(path, rawName, valBuf)
			if err != nil {
				continue
			}
		}
		out[rawName] = base64.StdEncoding.EncodeToString(valBuf[:vsz])
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

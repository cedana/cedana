package overlay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	runc_proto "buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/runc"
	securejoin "github.com/cyphar/filepath-securejoin"
	"github.com/rs/zerolog/log"
	"github.com/spf13/afero"
	"golang.org/x/sys/unix"
)

// RestoreOpts configures RestoreToUpperDirWithOpts.
type RestoreOpts struct {
	// FuseWhiteoutFallback allows unprivileged restores on filesystems where
	// mknod(S_IFCHR, 0, 0) or trusted.overlay.opaque returns EPERM (such as
	// overlay2 or nodev mounts) to fall back to .wh.<name> whiteout files and
	// user.overlay.opaque / user.fuseoverlayfs.opaque xattrs. Only fuse-overlayfs
	// reads those: a kernel overlay mounted without userxattr ignores them.
	FuseWhiteoutFallback bool
	// StrictOverlayMarkers fails the restore when an opaque-directory marker cannot be
	// set, instead of logging it: without the marker, the lower layer's entries of that
	// directory reappear in the mounted overlay.
	StrictOverlayMarkers bool
}

// RestoreToUpperDirWithOpts is RestoreToUpperDir with configurable restore options.
func RestoreToUpperDirWithOpts(ctx context.Context, dump afero.Fs, upperDir string, opts RestoreOpts) (restored bool, err error) {
	manifestFile, err := dump.Open(DumpRWLayerManifestKey)
	if err != nil {
		log.Debug().Err(err).Msg("no RW layer manifest found, skipping restore")
		return false, nil
	}
	return true, restoreFromManifest(ctx, dump, upperDir, manifestFile, opts)
}

func tryFuseWhiteoutFallback(fullPath string, fileType uint32, f *runc_proto.RWFile, mknodErr error, opts RestoreOpts) (handled bool, err error) {
	isWhiteout := fileType == syscall.S_IFCHR && f.GetDevMajor() == 0 && f.GetDevMinor() == 0
	if !isWhiteout || !opts.FuseWhiteoutFallback || !errors.Is(mknodErr, syscall.EPERM) {
		return false, nil
	}
	whPath := filepath.Join(filepath.Dir(fullPath), ".wh."+filepath.Base(fullPath))
	if err := replaceExisting(whPath); err != nil {
		return true, err
	}
	whFile, err := os.OpenFile(whPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|unix.O_NOFOLLOW, 0o700)
	if err != nil {
		return true, fmt.Errorf("failed to create fuse-overlayfs whiteout %s: %v", whPath, err)
	}
	whFile.Close()
	return true, nil
}

func restoreHardlink(reader *bufio.Reader, upperDir, fullPath, targetRel string) error {
	// Consume the terminating empty chunk emitted for S_IFREG framing uniformity.
	if err := writeFileContent(reader, io.Discard); err != nil {
		return err
	}
	targetPath, err := securejoin.SecureJoin(upperDir, targetRel)
	if err != nil {
		return fmt.Errorf("failed to resolve hardlink target %q: %v", targetRel, err)
	}
	if err := replaceExisting(fullPath); err != nil {
		return err
	}
	if err := os.Link(targetPath, fullPath); err != nil {
		return fmt.Errorf("failed to create hardlink %s -> %s: %v", fullPath, targetPath, err)
	}
	return nil
}

// tryOpaqueXattrFallback sets the user.* opaque markers that fuse-overlayfs reads when
// trusted.overlay.opaque returns EPERM. It returns an error when neither can be set (such as
// on a tmpfs that rejects user.* xattrs, before Linux 6.6).
func tryOpaqueXattrFallback(fullPath, name string, value []byte, setErr error, opts RestoreOpts) (handled bool, err error) {
	if name != opaqueXattr || !opts.FuseWhiteoutFallback || !errors.Is(setErr, syscall.EPERM) {
		return false, nil
	}
	errOverlay := unix.Lsetxattr(fullPath, "user.overlay.opaque", value, 0)
	errFuse := unix.Lsetxattr(fullPath, "user.fuseoverlayfs.opaque", value, 0)
	if errOverlay != nil && errFuse != nil {
		return true, fmt.Errorf("failed to set an opaque marker on %s: %s: %v; user.overlay.opaque: %v; user.fuseoverlayfs.opaque: %v",
			fullPath, opaqueXattr, setErr, errOverlay, errFuse)
	}
	return true, nil
}

const opaqueXattr = "trusted.overlay.opaque"

// isOpaqueMarker reports whether an xattr marks an overlayfs directory opaque: the trusted.*
// name, or the user.* name that a kernel overlay mounted with userxattr writes.
// user.fuseoverlayfs.opaque is not one: fuse-overlayfs also keeps a .wh..wh..opq file in the
// directory, which the restore writes as a regular file.
func isOpaqueMarker(name string) bool {
	return name == opaqueXattr || name == "user.overlay.opaque"
}

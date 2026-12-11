package apptainer

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/cedana/cedana/pkg/overlay"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"github.com/spf13/afero"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const shmFreeHeadroomBytes = uint64(64 << 20) // 64 MiB safety margin

// selectOverlayStageBase picks the parent directory for pre-mount overlay staging:
// CEDANA_APPTAINER_OVERLAY_STAGE_DIR if explicitly set, else /dev/shm when it has
// at least 2*upperBytes + 64 MiB free, else os.TempDir().
func selectOverlayStageBase(upperBytes uint64) string {
	if custom := strings.TrimSpace(os.Getenv(overlayStageDirEnv)); custom != "" {
		return custom
	}
	var st unix.Statfs_t
	if err := unix.Statfs("/dev/shm", &st); err == nil {
		avail := st.Bavail * uint64(st.Bsize)
		need := 2*upperBytes + shmFreeHeadroomBytes
		if avail >= need {
			return "/dev/shm"
		}
	}
	return os.TempDir()
}

// stageOverlayForRestore (--writable-tmpfs only) creates a private 0700 staging directory (<base>/.cedana-ovl-<job>-<uuid>)
// with upper/ and work/ subdirectories and extracts the dumped rw-layer batches into upper/
// BEFORE Apptainer mounts the container overlay.
func stageOverlayForRestore(ctx context.Context, dump afero.Fs, spec *overlaySpec, jobID uint32) (string, error) {
	if spec == nil || !spec.IsWritable() {
		return "", nil
	}
	base := selectOverlayStageBase(spec.UpperBytes)
	stageDir := filepath.Join(base, fmt.Sprintf(".cedana-ovl-%d-%s", jobID, uuid.NewString()[:12]))
	if err := os.Mkdir(stageDir, 0o700); err != nil {
		return "", status.Errorf(codes.Internal, "create overlay stage dir %s: %v", stageDir, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = removeRestoredTree(stageDir)
		}
	}()

	// Verify ownership and mode (O_NOFOLLOW via Lstat).
	var st syscall.Stat_t
	if err := syscall.Lstat(stageDir, &st); err != nil {
		return "", status.Errorf(codes.Internal, "lstat overlay stage dir %s: %v", stageDir, err)
	}
	curUID := os.Getuid()
	if (st.Mode&syscall.S_IFMT) != syscall.S_IFDIR || curUID < 0 || uint64(st.Uid) != uint64(curUID) || (st.Mode&0o077) != 0 {
		return "", status.Errorf(codes.PermissionDenied, "unsafe overlay stage dir %s (uid=%d mode=%#o)", stageDir, st.Uid, st.Mode&0o7777)
	}

	upperDir := filepath.Join(stageDir, "upper")
	workDir := filepath.Join(stageDir, "work")
	if err := os.Mkdir(upperDir, 0o755); err != nil {
		return "", status.Errorf(codes.Internal, "create overlay upper dir %s: %v", upperDir, err)
	}
	if err := os.Mkdir(workDir, 0o755); err != nil {
		return "", status.Errorf(codes.Internal, "create overlay work dir %s: %v", workDir, err)
	}

	restored, err := overlay.RestoreToUpperDirWithOpts(ctx, dump, upperDir, restoreOptsFor(spec))
	if err != nil {
		return "", status.Errorf(codes.Internal, "restore apptainer writable overlay into %s: %v", upperDir, err)
	}
	if !restored {
		return "", status.Errorf(codes.FailedPrecondition,
			"apptainer writable overlay checkpoint is missing or has unreadable %s", overlay.DumpRWLayerManifestKey)
	}

	cleanup = false
	return stageDir, nil
}

// removeRestoredTree removes path like os.RemoveAll. A restored upper layer can hold 0555
// or 0500 directories with entries, which os.RemoveAll cannot empty without
// CAP_DAC_OVERRIDE, so when the first attempt fails it gives each directory below path
// owner rwx and tries again.
func removeRestoredTree(path string) error {
	if err := os.RemoveAll(path); err == nil {
		return nil
	}
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		// Called before the directory is read, so a 0000 directory is opened after this.
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700) // it is removed next, so its other bits do not matter
		}
		return nil
	})
	return os.RemoveAll(path)
}

// restoreOptsFor returns the overlay restore options for the backend that will mount the
// upper dir. The restore engine has the job's UID, so trusted.* xattrs return EPERM: only
// fuse-overlayfs reads the user.* opaque markers and .wh.<name> whiteout files of the
// fallback, and a marker that cannot be set fails the restore rather than letting lower-layer
// entries reappear.
func restoreOptsFor(spec *overlaySpec) overlay.RestoreOpts {
	return overlay.RestoreOpts{
		FuseWhiteoutFallback: spec.Backend != "overlay",
		StrictOverlayMarkers: true,
	}
}

// rewriteHolderOverlayArgs rewrites the saved Apptainer ContainerArgs for the restore
// holder container so Apptainer mounts the pre-populated stageDir as the writable overlay:
//   - overlayWritableTmpfs: removes --writable-tmpfs[=<bool>] and appends --overlay <stageDir>.
//     An --overlay flag makes Apptainer ignore APPTAINER_OVERLAY, so when the read-only
//     overlays came from the environment, they go on the command line first, in order.
//   - every other mode, or no stageDir: returns ContainerArgs unchanged. A writable
//     --overlay <dir> is restored in place (restoreOverlayIntoHostDir), so the holder
//     mounts the directory that the user gave.
func rewriteHolderOverlayArgs(origArgs []string, ov *overlaySpec, stageDir string) []string {
	if ov == nil || ov.Mode != overlayWritableTmpfs || stageDir == "" {
		return append([]string(nil), origArgs...)
	}
	out := make([]string, 0, len(origArgs)+2*len(ov.ReadOnlyPaths)+2)
	for _, a := range origArgs {
		if a == "--writable-tmpfs" || strings.HasPrefix(a, "--writable-tmpfs=") {
			continue
		}
		out = append(out, a)
	}
	if !hasOverlayArg(origArgs) {
		for _, p := range ov.ReadOnlyPaths {
			out = append(out, "--overlay", p+":ro")
		}
	}
	return append(out, "--overlay", stageDir)
}

// hasOverlayArg reports whether args give --overlay in any form that inspectOverlay reads.
func hasOverlayArg(args []string) bool {
	for _, a := range args {
		if a == "--overlay" || a == "-o" || strings.HasPrefix(a, "--overlay=") || (strings.HasPrefix(a, "-o") && len(a) > 2) {
			return true
		}
	}
	return false
}

// holderOverlayEnvKeys are the environment forms of --writable-tmpfs and --overlay.
var holderOverlayEnvKeys = []string{
	"APPTAINER_WRITABLE_TMPFS", "SINGULARITY_WRITABLE_TMPFS",
	"APPTAINER_OVERLAY", "APPTAINER_OVERLAYIMAGE", "SINGULARITY_OVERLAY", "SINGULARITY_OVERLAYIMAGE",
}

// rewriteHolderOverlayEnv removes the environment forms of --writable-tmpfs and --overlay
// from the env of a holder that mounts its stage directory, as rewriteHolderOverlayArgs
// does for the flags. With --writable-tmpfs, Apptainer would put the session tmpfs on top,
// and the stage directory would not be the writable layer. The read-only overlays are on
// the command line, which Apptainer reads in place of APPTAINER_OVERLAY.
func rewriteHolderOverlayEnv(env []string, ov *overlaySpec, stageDir string) []string {
	if ov == nil || ov.Mode != overlayWritableTmpfs || stageDir == "" {
		return env
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); slices.Contains(holderOverlayEnvKeys, k) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// restoreOverlayIntoHostDir writes the checkpoint's upper layer into the user's writable
// --overlay directory, so that the restored payload's writes go to that directory and
// outlive the job. An existing upper/ is renamed to upper.cedana-prerestore-<id> first and
// is never deleted unless it is empty: it holds the writes that the original job made after
// the dump. work/ is kept, because overlayfs clears it at mount.
//
// It returns a rollback function that puts the original upper/ back. The caller calls it
// when the restore fails before the payload runs, after the holder has unmounted the overlay.
func restoreOverlayIntoHostDir(ctx context.Context, dump afero.Fs, spec *overlaySpec) (func(), error) {
	dir := spec.HostDir
	if dir == "" || !filepath.IsAbs(dir) {
		return nil, status.Errorf(codes.FailedPrecondition,
			"apptainer writable overlay checkpoint has no absolute host directory (host_dir=%q)", dir)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil, status.Errorf(codes.FailedPrecondition,
			"apptainer writable --overlay directory %q is not accessible on the restore node: %v", dir, err)
	}
	upperDir := filepath.Join(dir, "upper")
	workDir := filepath.Join(dir, "work")

	upperMode := os.FileMode(0o755)
	backup := ""
	hadUpper := false
	if info, err := os.Lstat(upperDir); err == nil {
		hadUpper = true
		if !info.IsDir() {
			return nil, status.Errorf(codes.FailedPrecondition, "apptainer overlay %s is not a directory", upperDir)
		}
		upperMode = info.Mode().Perm()
		backup = upperDir + ".cedana-prerestore-" + uuid.NewString()[:12]
		if err := os.Rename(upperDir, backup); err != nil {
			return nil, status.Errorf(codes.Internal, "move existing overlay upper %s aside: %v", upperDir, err)
		}
	} else if !os.IsNotExist(err) {
		return nil, status.Errorf(codes.Internal, "lstat overlay upper %s: %v", upperDir, err)
	}

	rollback := func() {
		if err := removeRestoredTree(upperDir); err != nil {
			log.Error().Err(err).Str("upper", upperDir).Str("backup", backup).
				Msg("failed to remove the restored Apptainer overlay upper; the original is kept at the backup path")
			return
		}
		switch {
		case backup != "":
			if err := os.Rename(backup, upperDir); err != nil {
				log.Error().Err(err).Str("backup", backup).Str("upper", upperDir).
					Msg("failed to put the original Apptainer overlay upper back; it is kept at the backup path")
			}
		case hadUpper: // it was empty and was removed
			_ = os.Mkdir(upperDir, upperMode)
		}
	}

	if err := os.Mkdir(upperDir, upperMode); err != nil {
		rollback()
		return nil, status.Errorf(codes.Internal, "create overlay upper dir %s: %v", upperDir, err)
	}
	if err := os.Mkdir(workDir, 0o755); err != nil && !os.IsExist(err) {
		rollback()
		return nil, status.Errorf(codes.Internal, "create overlay work dir %s: %v", workDir, err)
	}

	restored, err := overlay.RestoreToUpperDirWithOpts(ctx, dump, upperDir, restoreOptsFor(spec))
	if err != nil {
		rollback()
		return nil, status.Errorf(codes.Internal, "restore apptainer writable overlay into %s: %v", upperDir, err)
	}
	if !restored {
		rollback()
		return nil, status.Errorf(codes.FailedPrecondition,
			"apptainer writable overlay checkpoint is missing or has unreadable %s", overlay.DumpRWLayerManifestKey)
	}

	if backup != "" {
		if err := os.Remove(backup); err == nil {
			backup = "" // it was empty
		} else {
			log.Warn().Str("overlay_dir", dir).Str("kept_upper", backup).
				Msg("Apptainer overlay restored to the checkpoint; the previous upper layer is kept")
		}
	}
	return rollback, nil
}

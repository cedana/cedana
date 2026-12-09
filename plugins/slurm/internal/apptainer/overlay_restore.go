package apptainer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/cedana/cedana/pkg/overlay"
	"github.com/google/uuid"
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
	if custom := strings.TrimSpace(os.Getenv(OverlayStageDirEnv)); custom != "" {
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

// StageOverlayForRestore creates a private 0700 staging directory (<base>/.cedana-ovl-<job>-<uuid>)
// with upper/ and work/ subdirectories and extracts the dumped rw-layer batches into upper/
// BEFORE Apptainer mounts the container overlay.
func StageOverlayForRestore(ctx context.Context, dump afero.Fs, spec *OverlaySpec, jobID uint32) (string, error) {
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
			_ = os.RemoveAll(stageDir)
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

	restored, err := overlay.RestoreToUpperDirWithOpts(ctx, dump, upperDir, overlay.RestoreOpts{
		FuseWhiteoutFallback: true,
	})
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

// RewriteHolderOverlayArgs rewrites the saved Apptainer ContainerArgs for the restore
// holder container so Apptainer mounts the pre-populated stageDir as the writable overlay:
//   - OverlayWritableTmpfs: removes --writable-tmpfs and appends --overlay <stageDir>
//   - OverlayWritableDir: replaces the original writable --overlay <dir> with --overlay <stageDir>
//   - OverlayReadOnly / nil: returns ContainerArgs unchanged.
func RewriteHolderOverlayArgs(origArgs []string, ov *OverlaySpec, stageDir string) []string {
	if ov == nil || !ov.IsWritable() || stageDir == "" {
		return append([]string(nil), origArgs...)
	}

	out := make([]string, 0, len(origArgs)+2)
	switch ov.Mode {
	case OverlayWritableTmpfs:
		for _, a := range origArgs {
			if a == "--writable-tmpfs" {
				continue
			}
			out = append(out, a)
		}
		out = append(out, "--overlay", stageDir)
	case OverlayWritableDir:
		replaced := false
		for i := 0; i < len(origArgs); i++ {
			a := origArgs[i]
			if i == ov.OriginalArgIndex {
				replaced = true
				if a == "--overlay" || a == "-o" {
					out = append(out, "--overlay", stageDir)
					if i+1 < len(origArgs) {
						i++ // skip original path
					}
					continue
				}
				if strings.HasPrefix(a, "--overlay=") || strings.HasPrefix(a, "-o") {
					out = append(out, "--overlay", stageDir)
					continue
				}
			}
			out = append(out, a)
		}
		if !replaced {
			out = append(out, "--overlay", stageDir)
		}
	default:
		out = append(out, origArgs...)
	}
	return out
}

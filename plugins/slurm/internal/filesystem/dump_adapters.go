//go:build linux

package filesystem

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/plugins/slurm/internal/namespaces"
	"github.com/cedana/cedana/plugins/slurm/pkg/utils"
	"github.com/rs/zerolog/log"
	"github.com/spf13/afero"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The GPU controller's shared memory (cedana-gpu.<id>, .booking, .misc) and Cedana's
// internal Apptainer staging/helper entries (.cedana-*) are not archived; restore recreates them.
const (
	gpuControllerPrefix  = "cedana-gpu."
	cedanaInternalPrefix = ".cedana-"
)

// isGPUControllerShm tells the GPU controller's shared memory at the top of a private mount
func isGPUControllerShm(rel string, info fs.FileInfo) bool {
	if strings.Contains(rel, "/") || !strings.HasPrefix(rel, gpuControllerPrefix) {
		return false
	}
	if !info.IsDir() {
		return true // the segment, or its booking file
	}
	return strings.HasSuffix(rel, ".misc")
}

// isInternalMountEntry tells whether rel is a Cedana-managed internal entry at the top of a
// private mount (GPU controller shm or Apptainer staging directory) that must be skipped.
// Top-level user files such as ".cedana-notes" are preserved.
func isInternalMountEntry(rel string, info fs.FileInfo) bool {
	if info.IsDir() && !strings.Contains(rel, "/") && strings.HasPrefix(rel, cedanaInternalPrefix) {
		return true
	}
	return isGPUControllerShm(rel, info)
}

// notArchived is what to leave out of a private mount: the GPU controller's shared memory,
// Cedana's Apptainer internal staging/helper entries (.cedana-*), and the engine's own working
// files. A job in a mount namespace of its own is dumped from inside it, so the engine's working
// directory (utils.UseOwnTempDir) can be in the job's /tmp. Left out:
//   - engineTmp, this dump's working directory, by identity, wherever it is. The walk never offers
//     the mount itself, so a TMPDIR that is the mount (/tmp when unset) leaves nothing out. May be
//     nil.
//   - any directory at the top of the mount named like one, left by a dump that was killed. A
//     job's own directory named like that is left out too.
func notArchived(engineTmp fs.FileInfo) skipFunc {
	return func(rel string, info fs.FileInfo) bool {
		return isInternalMountEntry(rel, info) ||
			(engineTmp != nil && os.SameFile(info, engineTmp)) ||
			(info.IsDir() && !strings.Contains(rel, "/") && strings.HasPrefix(rel, utils.OWN_TEMP_DIR_PREFIX))
	}
}

// A job in a mount namespace of its own is dumped from inside it (see
// namespaces.AddRecognizedExternalNamespacesForDump), so CRIU dumps files by path and knows
// nothing of the mounts. The directories SLURM's namespace plugin gives the job (e.g. its /tmp)
// are made for it and removed with it, and the job restored into gets new, empty ones. So
// their contents go into the dump.
//
// Does nothing for a job without such directories.
func DumpPrivateMounts(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		details := req.GetDetails().GetSlurm()
		pid := details.GetPID()

		private, err := namespaces.SlurmMounts(pid, details.GetJobID())
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to recognize the job's private mounts: %v", err)
		}

		engineTmp, _ := os.Stat(os.TempDir()) // nil if it doesn't exist, and then it isn't in a mount
		skip := notArchived(engineTmp)

		var mounts []privateMount
		var total uint64

		for _, m := range private {
			log.Debug().Str("mountpoint", m.Mountpoint).Str("root", m.Root).Msg("private mount of the job")

			size, err := contentSize(pathInJob(pid, m.Mountpoint), skip)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to get size of private mount %s: %v", m.Mountpoint, err)
			}
			total += size

			mounts = append(mounts, privateMount{
				Mountpoint: m.Mountpoint,
				FSType:     m.FSType,
				Archive:    fmt.Sprintf("%s-%d.tar", PRIVATE_MOUNTS_PREFIX, len(mounts)),
			})
		}

		if len(mounts) == 0 {
			return next(ctx, opts, resp, req)
		}

		max := maxPrivateMountsSize()
		if total > max {
			return nil, status.Errorf(codes.FailedPrecondition,
				"private mounts of the job hold %d bytes, more than the %d allowed in a dump (set %s to change)", total, max, PRIVATE_MOUNTS_MAX_SIZE_ENV)
		}

		if opts.DumpFs == nil {
			return nil, status.Error(codes.FailedPrecondition, "dump filesystem is nil, cannot save private mounts")
		}
		if err := savePrivateMounts(opts.DumpFs, mounts); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to save private mounts to dump: %v", err)
		}

		dumpFs := opts.DumpFs

		// Post-dump the job is still frozen, so what's archived is what the images hold.
		// Callbacks run in reverse order of registration, so this is before any compression/upload of the dump.
		opts.CRIUCallback.Include(&criu_client.NotifyCallback{
			PostDumpFunc: func(ctx context.Context, _ *criu_proto.CriuOpts) error {
				left := max // the job was still running when checked above
				for _, m := range mounts {
					log.Debug().Str("mountpoint", m.Mountpoint).Str("archive", m.Archive).Msg("dumping private mount")
					written, err := archiveToDump(dumpFs, m.Archive, pathInJob(pid, m.Mountpoint), left, skip)
					if err != nil {
						return fmt.Errorf("failed to dump private mount %s: %w", m.Mountpoint, err)
					}
					left -= written
				}
				return nil
			},
		})

		return next(ctx, opts, resp, req)
	}
}

func archiveToDump(dumpFs afero.Fs, name, dir string, max uint64, skip skipFunc) (written uint64, err error) {
	file, err := dumpFs.Create(name)
	if err != nil {
		return 0, err
	}
	defer func() {
		if cerr := file.Close(); err == nil {
			err = cerr
		}
	}()

	return archiveDir(dir, file, max, skip)
}

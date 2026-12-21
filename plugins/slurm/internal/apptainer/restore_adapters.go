package apptainer

import (
	"context"
	"fmt"
	"os"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/channel"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/types"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// StartHolderForRestore detects checkpoints created from an Apptainer container
// (apptainer_container.json in opts.DumpFs). For non-Apptainer checkpoints it is a no-op.
// For Apptainer checkpoints it stages a --writable-tmpfs overlay pre-mount, or restores
// a writable --overlay <dir> in place (the user's directory keeps every later write), starts the holder
// container, sets req.Details.Slurm.PID = holder.PID for private mount extraction,
// configures opts.CRIU.SetLauncher, and keeps the holder alive until the restored
// payload exits.
func StartHolderForRestore(next types.Restore) types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		spec, err := loadSpecFromDump(opts.DumpFs)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "load %s: %v", containerSpecFile, err)
		}
		if spec == nil {
			return next(ctx, opts, resp, req)
		}
		if spec.CriuMode == criuModeHostRoot {
			return nil, status.Errorf(codes.FailedPrecondition,
				"checkpoint requires %q CRIU mode, which is not supported by Wave 1 chroot-fallback restore",
				spec.CriuMode)
		}
		if !config.Global.Slurm.ApptainerEnabled() {
			return nil, status.Errorf(codes.FailedPrecondition,
				"checkpoint was taken from an Apptainer container, but the Apptainer integration is disabled on this node")
		}

		if _, err := os.Stat(nsenterPath); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition,
				"Apptainer namespace helper %s is missing (run cedana-slurm setup on this node): %v",
				nsenterPath, err)
		}
		if err := verifyBundleStamp(criuBundleDir); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition,
				"Apptainer CRIU bundle %s is missing or failed integrity verification (run cedana-slurm setup on this node): %v",
				criuBundleDir, err)
		}

		jobID := req.GetDetails().GetSlurm().GetJobID()
		var stageDir string
		overlayRollback := func() {}
		switch {
		case spec.Overlay != nil && spec.Overlay.Mode == overlayWritableDir:
			// Restored in place: the holder mounts the directory that the user gave.
			rollback, err := restoreOverlayIntoHostDir(ctx, opts.DumpFs, spec.Overlay)
			if err != nil {
				return nil, err
			}
			overlayRollback = rollback
		case spec.Overlay.IsWritable():
			stageDir, err = stageOverlayForRestore(ctx, opts.DumpFs, spec.Overlay, jobID)
			if err != nil {
				return nil, err
			}
		}

		gpuCfg := resolveRestoreGPU(ctx, opts.Plugins)
		holder, err := launchHolderWithGPU(ctx, spec, stageDir, jobID, gpuCfg)
		if err != nil {
			if stageDir != "" {
				_ = removeRestoredTree(stageDir)
			}
			overlayRollback()
			return nil, err
		}

		holderPIDInt, ok := pidToInt(holder.PID)
		if !ok {
			holder.Stop()
			overlayRollback()
			return nil, status.Errorf(codes.Internal, "invalid Apptainer holder PID %d", holder.PID)
		}

		origSlurmPID := req.Details.Slurm.PID
		req.Details.Slurm.PID = holder.PID

		// The restore engine has the UID of the job in each mode.
		stageBase := fmt.Sprintf("/dev/shm/.cedana-%d-%s", jobID, uuid.NewString()[:12])
		nsList := spec.Namespaces.MaskListFor(uint32(os.Getuid()), uint32(os.Getuid()))
		opts.CRIU.SetLauncher(newNsenterLauncher(nsenterPath, holderPIDInt, req.GetCriu().GetImagesDir(), stageBase, nsList, spec.Namespaces))

		log.Info().
			Uint32("holder_pid", holder.PID).
			Str("image", spec.ImagePath).
			Strs("namespaces", nsList).
			Str("overlay_stage", stageDir).
			Str("overlay_dir", spec.Overlay.GetHostDir()).
			Msg("Apptainer restore holder ready; configuring cedana-nsenter restore")

		innerCode, err := next(ctx, opts, resp, req)
		if err != nil {
			req.Details.Slurm.PID = origSlurmPID
			holder.Stop()
			overlayRollback()
			return nil, err
		}

		// Replace the temporary holder PID with the restored payload PID before returning
		// to ManageRestore, which persists req.Details for subsequent managed dumps.
		if resp.GetPID() > 0 {
			req.Details.Slurm.PID = resp.GetPID()
		} else {
			req.Details.Slurm.PID = origSlurmPID
		}

		// Keep holder alive while the restored payload runs; tear it down only after exit.
		exitCh := make(chan int, 1)
		go func() {
			exitStatus := 0
			if innerCode != nil {
				if c, ok := <-innerCode(); ok {
					exitStatus = c
				}
			}
			holder.Stop()
			exitCh <- exitStatus
			close(exitCh)
		}()

		return channel.Broadcaster(exitCh), nil
	}
}

package apptainer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/config"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/keys"
	"github.com/cedana/cedana/pkg/overlay"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/plugins/slurm/internal/credentials"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	nsenterPath     = defaultNsenterPath
	criuBundleDir   = defaultCriuBundleDir
	starterWaitMax  = 5 * time.Second
	signalProcessFn = syscall.Kill
)

func waitProcExit(pid uint32, timeout time.Duration) {
	if pid == 0 {
		return
	}
	p := filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10))
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// jobCreds returns the real UID, the real GID, and the supplementary groups of the
// payload. They are kernel state: utils.FillProcessState reads them from /proc.
func jobCreds(state *daemon.ProcessState) (uid, gid uint32, groups []uint32, err error) {
	uids, gids := state.GetUIDs(), state.GetGIDs()
	if len(uids) == 0 || len(gids) == 0 {
		return 0, 0, nil, status.Error(codes.Internal, "missing UIDs/GIDs in process state")
	}
	return uids[0], gids[0], state.GetGroups(), nil
}

// PrepareApptainerForDump detects whether the target SLURM job PID runs inside an
// Apptainer container. It is a no-op for non-Apptainer jobs and when the configuration
// disables the integration (slurm.apptainer=false). For Apptainer jobs it:
//   - validates the launch record, overlay mode, and optional namespaces,
//   - configures opts.CRIU to run criu swrk inside the container's namespaces via cedana-nsenter,
//   - coordinates SIGSTOP/SIGCONT/SIGKILL of the outer batch shell on stop-dumps,
//   - snapshots writable overlay upperdir in PostDumpFunc while tasks are frozen, and
//   - writes apptainer_container.json to opts.DumpFs.
func PrepareApptainerForDump(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		// Server.Freeze and Server.Unfreeze reuse pluginDumpMiddleware with no DumpFs.
		// Those operations only freeze/unfreeze the SLURM cgroup and GPU controller and
		// must not write a checkpoint spec or configure a CRIU launcher; still set
		// GPU_ATTACHED_ANCESTOR_CONTEXT_KEY when targeting an Apptainer payload so
		// gpu.Freeze/gpu.Unfreeze find the controller attached to the outer batch shell.
		if opts.DumpFs == nil {
			details := req.GetDetails().GetSlurm()
			rec, _, _, err := lookupLaunchForPayload(details.GetPID(), details.GetJobID())
			if err != nil {
				// lookupLaunchForPayload can fail either after recognizing Apptainer
				// ancestry (launch/holder record missing or unreadable) or if /proc/<pid>
				// could not be read (e.g. process exited). Log it and enable GPU ancestor
				// lookup so Freeze/Unfreeze (especially Unfreeze if /tmp was cleaned) can
				// still locate an outer batch shell's GPU controller; AttachedAncestor falls
				// back safely to the payload PID if no ancestor controller is attached.
				log.Warn().Err(err).
					Uint32("pid", details.GetPID()).
					Uint32("job_id", details.GetJobID()).
					Msg("Apptainer payload lookup failed during freeze/unfreeze; enabling GPU ancestor lookup")
				ctx = context.WithValue(ctx, keys.GPU_ATTACHED_ANCESTOR_CONTEXT_KEY, true)
			} else if rec != nil {
				ctx = context.WithValue(ctx, keys.GPU_ATTACHED_ANCESTOR_CONTEXT_KEY, true)
			}
			return next(ctx, opts, resp, req)
		}
		details := req.GetDetails().GetSlurm()
		pid := details.GetPID()
		jobID := details.GetJobID()

		// Identify Apptainer containers before checking ApptainerEnabled so an
		// Apptainer job on an opted-out node fails closed instead of falling through
		// to host-namespace CRIU.
		rec, starterPID, shellPID, err := lookupLaunchForPayload(pid, jobID)
		if err != nil {
			return nil, err
		}
		if rec == nil {
			return next(ctx, opts, resp, req)
		}
		if !config.Global.Slurm.ApptainerEnabled() {
			return nil, status.Errorf(codes.FailedPrecondition,
				"process %d is inside an Apptainer container, but Apptainer checkpoint/restore is disabled on this node", pid)
		}
		if _, err := os.Stat(nsenterPath); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition,
				"Apptainer namespace helper %s is missing (run cedana-slurm setup on this worker node): %v",
				nsenterPath, err)
		}
		if err := verifyBundleStamp(criuBundleDir); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition,
				"Apptainer CRIU bundle %s is missing or failed integrity verification (run cedana-slurm setup on this worker node): %v",
				criuBundleDir, err)
		}

		uid, gid, groups, err := jobCreds(resp.GetState())
		if err != nil {
			return nil, err
		}
		// In root mode, every access to a path that the launch record names uses the
		// file-system credentials of the job: validateLiveContainer and inspectOverlay here,
		// and in PostDumpFunc DumpUpperDir, which reads the upper directory and writes the
		// rw-layer files, and saveSpecToDump. The other reads and writes of this adapter
		// (/proc, the namespace helper and the spec of a non-writable overlay) run as root.
		var ovSpec *overlaySpec
		if err := credentials.RunAsJobUser(uid, gid, groups, func() (e error) {
			if e = validateLiveContainer(rec); e != nil {
				return e
			}
			ovSpec, e = inspectOverlay(pid, starterPID, rec)
			return e
		}); err != nil {
			return nil, err
		}
		nsSpec, err := inspectNamespaces(pid, namespaceRefPID(starterPID, shellPID), rec)
		if err != nil {
			return nil, err
		}

		spec := specFromLaunchRecord(rec)
		spec.CriuMode = criuModeChrootFallback
		spec.Overlay = ovSpec
		spec.Namespaces = nsSpec

		// A writable overlay's spec carries UpperBytes, known only after PostDumpFunc
		// dumps the upper dir, so that spec is written there, once.
		if !ovSpec.IsWritable() {
			if err := saveSpecToDump(opts.DumpFs, spec); err != nil {
				return nil, status.Errorf(codes.Internal, "save %s: %v", containerSpecFile, err)
			}
		}

		targetPID, ok := pidToInt(pid)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "invalid Apptainer payload PID %d", pid)
		}

		stageBase := fmt.Sprintf("/dev/shm/.cedana-%d-%s", jobID, uuid.NewString()[:12])
		hostCkptDir := req.GetCriu().GetImagesDir()
		ownerUID, err := readProcRealUID(pid)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "read the UID of the Apptainer payload %d: %v", pid, err)
		}
		nsList := nsSpec.MaskListFor(uint32(os.Getuid()), ownerUID)
		// Before SetLauncher and before the outer shell gets a signal.
		if err := refuseUserNamespaceOutside(nsSpec, uint32(os.Getuid()), ownerUID); err != nil {
			return nil, err
		}

		opts.CRIU.SetLauncher(newNsenterLauncher(nsenterPath, targetPID, hostCkptDir, stageBase, nsList, nsSpec))

		log.Info().
			Uint32("payload_pid", pid).
			Uint32("starter_pid", starterPID).
			Uint32("shell_pid", shellPID).
			Str("image", spec.ImagePath).
			Strs("namespaces", nsList).
			Msg("Apptainer container detected; configuring cedana-nsenter dump")

		stopDump := !req.GetCriu().GetLeaveRunning()
		dumpFs := opts.DumpFs
		shellPIDInt, hasShellPID := pidToInt(shellPID)
		if hasShellPID && shellPID != 0 && !shellSignalAllowed(shellPID, ownerUID) {
			log.Warn().Uint32("shell_pid", shellPID).Uint32("job_uid", ownerUID).
				Msg("outer batch shell is not a process of the job below cedana-slurm-task; it gets no signal")
			hasShellPID = false
		}
		stoppedShell := false

		opts.CRIUCallback.Include(&criu_client.NotifyCallback{
			InitializeDumpFunc: func(ctx context.Context, _ *criu_proto.CriuOpts) error {
				if stopDump && hasShellPID && shellPIDInt > 1 {
					if err := signalProcessFn(shellPIDInt, syscall.SIGSTOP); err != nil {
						log.Warn().Err(err).Uint32("shell_pid", shellPID).Msg("failed to SIGSTOP outer batch shell before stop-dump")
					} else {
						stoppedShell = true
					}
				}
				return nil
			},
			PostDumpFunc: func(ctx context.Context, _ *criu_proto.CriuOpts) error {
				if !ovSpec.IsWritable() {
					return nil
				}
				return credentials.RunAsJobUser(uid, gid, groups, func() error {
					if ovSpec.KernelNoUserXattr {
						if err := overlay.CheckKernelOverlayOpaque(ovSpec.HostUpperPath, ovSpec.skipMounts(), hasCapSysAdminFn()); err != nil {
							return fmt.Errorf("kernel overlay opaque check after freeze: %w", err)
						}
					}
					written, err := overlay.DumpUpperDir(ctx, dumpFs, ovSpec.HostUpperPath, overlay.DumpOpts{
						SkipMounts:          ovSpec.skipMounts(),
						MaxBytes:            maxOverlaySize(),
						RefuseTrustedOpaque: ovSpec.KernelNoUserXattr,
					})
					if err != nil {
						return fmt.Errorf("dump apptainer writable overlay upperdir: %w", err)
					}
					spec.Overlay.UpperBytes = written
					if err := saveSpecToDump(dumpFs, spec); err != nil {
						return fmt.Errorf("save %s: %w", containerSpecFile, err)
					}
					return nil
				})
			},
			FinalizeDumpFunc: func(ctx context.Context, _ *criu_proto.CriuOpts, dumpErr error) error {
				if !stoppedShell {
					return nil
				}
				if dumpErr != nil {
					_ = signalProcessFn(shellPIDInt, syscall.SIGCONT)
					return nil
				}
				// Allow starter to unmount session FUSE/tmpfs cleanly after CRIU killed payload,
				// then kill the stopped outer shell so it does not print "Killed" or run trailing lines.
				waitProcExit(starterPID, starterWaitMax)
				_ = signalProcessFn(shellPIDInt, syscall.SIGKILL)
				return nil
			},
		})

		// The GPU controller of a SLURM job is attached to the batch shell, which started
		// the container: the GPU adapters look it up through the payload's ancestors.
		ctx = context.WithValue(ctx, keys.GPU_ATTACHED_ANCESTOR_CONTEXT_KEY, true)
		return next(ctx, opts, resp, req)
	}
}

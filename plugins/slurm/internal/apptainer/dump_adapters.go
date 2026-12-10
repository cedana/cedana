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
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/overlay"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/plugins/slurm/internal/credentials"
	"github.com/cedana/cedana/plugins/slurm/pkg/keys"
	"github.com/google/uuid"
	"github.com/opencontainers/runc/libcontainer/configs"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	nsenterPath     = DefaultNsenterPath
	criuBundleDir   = DefaultCriuBundleDir
	starterWaitMax  = 5 * time.Second
	signalProcessFn = syscall.Kill
)

func apptainerHandledNamespaceMap(ns *NamespaceSpec) map[configs.NamespaceType]bool {
	m := map[configs.NamespaceType]bool{
		configs.NEWNS: true,
	}
	if ns == nil {
		return m
	}
	if ns.PID {
		m[configs.NEWPID] = true
	}
	if ns.NetLoopback {
		m[configs.NEWNET] = true
	}
	if ns.IPC {
		m[configs.NEWIPC] = true
	}
	if ns.UTS {
		m[configs.NEWUTS] = true
	}
	if ns.Fakeroot || ns.UserNS {
		m[configs.NEWUSER] = true
	}
	return m
}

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
// Apptainer container. For non-Apptainer jobs it is a no-op. For Apptainer jobs it:
//   - validates the launch record, overlay mode, and optional namespaces,
//   - configures opts.CRIU to run criu swrk inside the container's namespaces via cedana-nsenter,
//   - coordinates SIGSTOP/SIGCONT/SIGKILL of the outer batch shell on stop-dumps,
//   - snapshots writable overlay upperdir in PostDumpFunc while tasks are frozen, and
//   - writes apptainer_container.json to opts.DumpFs.
func PrepareApptainerForDump(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		details := req.GetDetails().GetSlurm()
		pid := details.GetPID()
		jobID := details.GetJobID()

		rec, starterPID, shellPID, err := LookupLaunchForPayload(pid, jobID)
		if err != nil {
			return nil, err
		}
		if rec == nil {
			return next(ctx, opts, resp, req)
		}

		if err := ValidateLiveContainer(rec); err != nil {
			return nil, err
		}
		uid, gid, groups, err := jobCreds(resp.GetState())
		if err != nil {
			return nil, err
		}
		// In root mode 2 calls use the file-system credentials of the job: InspectOverlay
		// here, which reads paths of the launch record, and DumpUpperDir in PostDumpFunc,
		// which reads the upper directory and writes the rw-layer files. The other reads
		// and writes of this adapter run as root.
		var ovSpec *OverlaySpec
		if err := credentials.RunAsJobUser(uid, gid, groups, func() (e error) {
			ovSpec, e = InspectOverlay(pid, starterPID, rec)
			return e
		}); err != nil {
			return nil, err
		}
		nsSpec, err := InspectNamespaces(pid, shellPID, rec)
		if err != nil {
			return nil, err
		}

		if _, err := os.Stat(nsenterPath); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition,
				"Apptainer namespace helper %s is missing (run cedana-slurm setup on this worker node): %v",
				nsenterPath, err)
		}

		spec := SpecFromLaunchRecord(rec)
		spec.Overlay = ovSpec
		spec.Namespaces = nsSpec

		if err := SaveSpecToDump(opts.DumpFs, spec); err != nil {
			return nil, status.Errorf(codes.Internal, "save %s: %v", ContainerSpecFile, err)
		}

		targetPID, ok := pidToInt(pid)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "invalid Apptainer payload PID %d", pid)
		}

		stageBase := fmt.Sprintf("/dev/shm/.cedana-%s", uuid.NewString()[:12])
		hostCkptDir := req.GetCriu().GetImagesDir()
		ownerUID, err := readProcRealUID(pid)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "read the UID of the Apptainer payload %d: %v", pid, err)
		}
		nsList := nsSpec.MaskListFor(uint32(os.Getuid()), ownerUID)
		// Before SetNamespaceWrapper and before the outer shell gets a signal.
		if err := refuseUserNamespaceOutside(nsSpec, uint32(os.Getuid()), ownerUID); err != nil {
			return nil, err
		}

		opts.CRIU.SetNamespaceWrapper(nsenterPath, targetPID, hostCkptDir, stageBase, nsList)
		if nsSpec != nil && nsSpec.PID && nsSpec.ContainerRootPID > 0 {
			opts.CRIU.SetTargetPIDOverride(nsSpec.ContainerRootPID)
		}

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
					written, err := overlay.DumpUpperDir(ctx, dumpFs, ovSpec.HostUpperPath, overlay.DumpOpts{
						SkipMounts: apptainerOverlaySkipMounts,
						MaxBytes:   MaxOverlaySize(),
					})
					if err != nil {
						return fmt.Errorf("dump apptainer writable overlay upperdir: %w", err)
					}
					spec.Overlay.UpperBytes = written
					if err := SaveSpecToDump(dumpFs, spec); err != nil {
						return fmt.Errorf("update %s with overlay size: %w", ContainerSpecFile, err)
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

		ctx = context.WithValue(ctx, keys.APPTAINER_NS_HANDLED_CONTEXT_KEY, apptainerHandledNamespaceMap(nsSpec))

		return next(ctx, opts, resp, req)
	}
}

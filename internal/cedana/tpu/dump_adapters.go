package tpu

import (
	"context"
	"errors"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/pjrt"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/utils"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Adapter that dumps the PJRT worker of a job with TPU support before CRIU dumps the job.
func Dump(workers *Workers) types.Adapter[types.Dump] {
	return func(next types.Dump) types.Dump {
		return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
			state := resp.GetState()
			if state == nil {
				return nil, status.Errorf(codes.InvalidArgument, "missing state. at least PID is required in resp.state")
			}
			pid := state.GetPID()
			env, err := workers.host.Environ(pid)
			if err != nil || utils.Getenv(env, pjrt.ENV_SOCKET) == "" {
				return next(ctx, opts, resp, req) // no TPU support
			}
			if !opts.Plugins.IsInstalled(pjrt.PLUGIN_NAME) {
				return nil, status.Errorf(codes.FailedPrecondition, "Please install the TPU plugin to dump with TPU support")
			}
			if streams(req) > 0 {
				return nil, status.Errorf(codes.FailedPrecondition, "a dump with TPU support cannot use streams")
			}
			if workers.host.Frozen(pid) {
				return nil, status.Errorf(codes.FailedPrecondition, "the container of PID %d is frozen with its TPU worker, thaw it to dump", pid)
			}
			wk, err := workers.get(pid)
			if err != nil {
				return nil, status.Errorf(codes.FailedPrecondition, "failed to dump TPU state: %v", err)
			}
			state.TPUEnabled = true
			// The worker writes meta.bin and buffers.bin at the top of the images directory:
			// remote storage such as CSX keeps no subdirectory of a checkpoint.
			dir := req.GetCriu().GetImagesDir()
			mode := map[bool]string{false: MODE_EXIT, true: MODE_DETACH}[req.GetCriu().GetLeaveRunning()]
			opts.CRIUCallback.Include(holdWithPtrace(wk.pid)) // not the cgroup freezer: the worker is in the cgroup

			serving, derr := workers.dump(ctx, pid, wk, dir, mode)
			switch {
			case derr != nil && serving:
				return nil, status.Errorf(codes.Internal, "failed to dump TPU state, the job runs on: %v", derr)
			case derr != nil:
				err = status.Errorf(codes.Internal, "failed to dump TPU state: %v", derr)
			default:
				code, err = next(ctx, opts, resp, req) // CRIU
			}
			if mode == MODE_EXIT && err == nil {
				return code, nil // CRIU ended the job
			}
			if mode == MODE_DETACH {
				aerr := workers.attach(ctx, pid, wk)
				if aerr == nil {
					return code, err // the job runs on with its worker
				}
				err = errors.Join(err, aerr)
			}
			workers.kill(pid, wk) // the proxy would wait for a worker with no limit
			return nil, status.Errorf(codes.Internal, "no TPU worker serves the job after the dump, killed PID %d: %v", pid, err)
		}
	}
}

// The number of streams of the dump, as pluginDumpStorage selects it: the
// streamer uploads only its img-N shards, not meta.bin and buffers.bin.
func streams(req *daemon.DumpReq) int32 {
	if n := req.GetStreams(); n != 0 {
		return n
	}
	return config.Global.Checkpoint.Streams
}

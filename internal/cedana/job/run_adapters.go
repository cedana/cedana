package job

import (
	"context"
	"fmt"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/types"
	"github.com/rb-go/namegen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const DEFAULT_LOG_PATH_FORMATTER string = "/var/log/cedana-output-%s.log"

// Adapter that manages the job state.
// Also attaches GPU support to the job, if requested.
// Allows management of existing processes as well (not started by the daemon).
func Manage(jobs Manager) types.Adapter[types.Run] {
	return func(next types.Run) types.Run {
		return func(ctx context.Context, opts types.Opts, resp *daemon.RunResp, req *daemon.RunReq) (code func() <-chan int, err error) {
			if req.JID == "" {
				req.JID = namegen.GetName(1)
			}

			job, err := jobs.New(req.JID, req.Type)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to create new job: %v", err)
			}

			if !req.Attachable {
				if req.Log == "" {
					req.Log = fmt.Sprintf(DEFAULT_LOG_PATH_FORMATTER, job.JID)
				}
			}

			job.SetLog(req.Log)
			job.SetDetails(req.Details)

			// A process this starts gets a child lifetime, so it can be cancelled on its own. An
			// existing process was not started here, so it keeps the parent's.
			cancel := func() {}
			if req.Action == daemon.RunAction_START_NEW {
				var lifetime context.Context
				lifetime, cancel = context.WithCancel(opts.Lifetime)
				opts.Lifetime = lifetime
			}

			code, err = next(ctx, opts, resp, req)
			if err != nil {
				cancel()
				jobs.Delete(job.JID)
				return nil, err
			}

			job.SetDetails(req.Details) // Set again, in case they got modified

			err = jobs.Manage(opts.Lifetime, job.JID, resp.PID, code())
			if err != nil {
				cancel()
				jobs.Delete(job.JID)
				return nil, status.Errorf(codes.Internal, "failed to manage job: %v", err)
			}
			go func() { <-jobs.Done(job.JID); cancel() }() // once the job and its cleanup are done

			return code, nil
		}
	}
}

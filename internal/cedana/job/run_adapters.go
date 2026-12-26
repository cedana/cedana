package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/types"
	"github.com/rb-go/namegen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const DEFAULT_LOG_PATH_FORMATTER string = "/var/log/cedana-output-%s.log"

// createLog makes sure of the file where a job's output goes if nobody says where, for its user alone to
// read. Only root can create files there.
func createLog(jid string, uid, gid uint32) (string, error) {
	path := fmt.Sprintf(DEFAULT_LOG_PATH_FORMATTER, jid)
	// One of a job of another user, that had this JID before
	if info, err := os.Lstat(path); err == nil && info.Sys().(*syscall.Stat_t).Uid != uid {
		if err := os.Remove(path); err != nil {
			return "", err
		}
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return "", err
	}
	return path, errors.Join(file.Chown(int(uid), int(gid)), file.Close())
}

// Adapter that manages the job state.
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

			if !req.Attachable && req.Log == "" {
				uid, gid := req.UID, req.GID
				if req.Action != daemon.RunAction_START_NEW { // it may be another user's, who writes to it once restored
					if info, err := os.Stat(fmt.Sprintf("/proc/%d", req.GetDetails().GetProcess().GetPID())); err == nil {
						uid, gid = info.Sys().(*syscall.Stat_t).Uid, info.Sys().(*syscall.Stat_t).Gid
					}
				}
				if req.Log, err = createLog(job.JID, uid, gid); err != nil {
					jobs.Delete(job.JID)
					return nil, status.Errorf(codes.Internal, "failed to create the job's log: %v", err)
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

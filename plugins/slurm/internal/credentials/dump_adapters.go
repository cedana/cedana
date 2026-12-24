package credentials

import (
	"context"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// CheckCredentialsAfterSeize fails a dump when a seized task is not fully owned by the job
// user. It runs in the query-ext-files notification, which CRIU sends after it has seized
// each task and before it dumps the memory of a task. No task can call execve between the
// check and the dump, and a refused dump has no image file with memory. It is the last
// adapter of DumpMiddleware of this plugin: NotifyCallbackMulti runs the callbacks in
// reverse order, so the check runs before the query-ext-files callbacks of the other
// adapters of the plugin. The callbacks of the core adapters, which are included after
// the plugin, run before the check. CRIU waits for each reply before it dumps memory.
func CheckCredentialsAfterSeize(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (func() <-chan int, error) {
		root := resp.GetState().GetPID()
		if root == 0 {
			root = req.GetDetails().GetSlurm().GetPID()
		}
		checked := false
		opts.CRIUCallback.Include(&criu_client.NotifyCallback{
			QueryExtFilesFunc: func(context.Context) ([]string, error) {
				uids, gids := resp.GetState().GetUIDs(), resp.GetState().GetGIDs()
				if len(uids) == 0 || len(gids) == 0 {
					return nil, status.Error(codes.Internal, "missing UIDs/GIDs in process state")
				}
				if err := checkSeizedTree(root, uids[0], gids[0]); err != nil {
					return nil, status.Errorf(codes.FailedPrecondition, "refusing the dump after task seizure: %v", err)
				}
				checked = true
				return nil, nil
			},
			// A CRIU that does not send query-ext-files dumps with no check: fail the dump.
			PostDumpFunc: func(context.Context, *criu_proto.CriuOpts) error {
				if !checked {
					return status.Error(codes.FailedPrecondition,
						"CRIU sent no query-ext-files notification, so the seized tasks were not checked")
				}
				return nil
			},
		})
		return next(ctx, opts, resp, req)
	}
}

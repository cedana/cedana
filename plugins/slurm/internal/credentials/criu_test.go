package credentials

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	slurmpb "buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/slurm"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/types"
	"google.golang.org/protobuf/proto"
)

// T31 with the real CRIU: CEDANA_TEST_CRIU_TREES is "<name>=<pid>,..." of process trees of
// UID 1001 that a root shell started, and "ok-" names the trees that must dump. A refused
// dump must leave no pages-*.img file. Run as root (root mode) and as UID 1001 with
// CAP_SYS_PTRACE and CAP_CHECKPOINT_RESTORE (UNPRIVILEGED=1 mode).
func TestCheckCredentialsWithRealCRIU(t *testing.T) {
	trees := os.Getenv("CEDANA_TEST_CRIU_TREES")
	if trees == "" {
		t.Skip("CEDANA_TEST_CRIU_TREES is not set")
	}
	for _, kv := range strings.Split(trees, ",") {
		name, pidStr, _ := strings.Cut(kv, "=")
		pid, err := strconv.Atoi(pidStr)
		if err != nil {
			t.Fatal(err)
		}
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp("/var/tmp", "criu-"+name+"-")
			if err != nil {
				t.Fatal(err)
			}
			d, err := os.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			cb := &criu_client.NotifyCallbackMulti{}
			opts := types.Opts{CRIU: criu_client.MakeCriu(), CRIUCallback: cb}
			req := &daemon.DumpReq{
				Criu: &criu_proto.CriuOpts{
					Pid: proto.Int32(int32(pid)), ImagesDirFd: proto.Int32(int32(d.Fd())),
					LogFile: proto.String("dump.log"), LogLevel: proto.Int32(4), LeaveRunning: proto.Bool(true),
				},
				Details: &daemon.Details{Slurm: &slurmpb.Slurm{PID: uint32(pid)}},
			}
			resp := &daemon.DumpResp{State: &daemon.ProcessState{UIDs: []uint32{1001}, GIDs: []uint32{1001}}}
			_, err = CheckCredentialsAfterSeize(func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (func() <-chan int, error) {
				_, err := opts.CRIU.Dump(ctx, req.Criu, opts.CRIUCallback)
				return nil, err
			})(context.Background(), opts, resp, req)
			pages, _ := filepath.Glob(filepath.Join(dir, "pages-*.img"))
			t.Logf("%s: err=%v, pages=%d", name, err, len(pages))
			if strings.HasPrefix(name, "ok-") {
				if err != nil || len(pages) == 0 {
					t.Fatalf("the dump of the job's own tree failed: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "refusing the dump after task seizure") {
				t.Fatalf("dump not refused by the check: %v", err)
			}
			if len(pages) != 0 {
				t.Fatalf("a refused dump left %v", pages)
			}
			if _, err := os.Stat(filepath.Join("/proc", pidStr)); err != nil {
				t.Fatalf("the tree did not survive the refused dump: %v", err)
			}
		})
	}
}

package job

import (
	"context"
	"os"
	"testing"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	slurmpb "buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/slurm"
	"github.com/cedana/cedana/pkg/types"
)

func TestSetPIDForDumpSynchronizesManagedPIDOverStaleDetailsPID(t *testing.T) {
	selfPID := uint32(os.Getpid())
	var seenDetailsPID, seenStatePID uint32

	mw := SetPIDForDump(func(_ context.Context, _ types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (func() <-chan int, error) {
		seenDetailsPID = req.GetDetails().GetSlurm().GetPID()
		seenStatePID = resp.GetState().GetPID()
		return nil, nil
	})

	// Simulate a daemon-restored managed job whose saved details carried a stale donor PID
	// different from the canonical managed State.PID.
	req := &daemon.DumpReq{
		Details: &daemon.Details{
			Slurm: &slurmpb.Slurm{JobID: 123, PID: selfPID + 9999},
		},
	}
	resp := &daemon.DumpResp{
		State: &daemon.ProcessState{PID: selfPID},
	}

	if _, err := mw(context.Background(), types.Opts{}, resp, req); err != nil {
		t.Fatalf("SetPIDForDump rejected managed dump with stale details PID: %v", err)
	}
	if seenStatePID != selfPID || seenDetailsPID != selfPID {
		t.Fatalf("got statePID=%d detailsPID=%d, want both %d", seenStatePID, seenDetailsPID, selfPID)
	}
}

package gpu

import (
	"context"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
)

// Jobs follows the jobs of the daemon for their GPU controllers (see job.Follower)
type Jobs struct{ Manager }

// Synced marks a job that a controller was attached to since its state was last read
func (j Jobs) Synced(state *daemon.ProcessState) bool {
	if state.GetGPUEnabled() || !j.IsAttached(state.GetPID()) {
		return false
	}
	state.GPUEnabled = true
	return true
}

func (j Jobs) Exited(ctx context.Context, pid uint32) {
	j.Detach(ctx, pid) // fails for a job with no controller
}

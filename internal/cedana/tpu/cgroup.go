package tpu

// The worker runs in the cgroup of its job (linuxHost.Start), so the cgroup freezer of a dump
// would freeze the worker too, and `attach` would wait for the thaw. A TPU dump therefore holds
// the processes outside the dumped tree with ptrace, as internal/cedana/gpu/cgroup.go does.

import (
	"context"
	"fmt"
	"os"
	"time"

	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/cgroups"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/pjrt"
	"github.com/cedana/cedana/pkg/ptrace"
	"github.com/rs/zerolog/log"
)

const HOLD_TIMEOUT = 30 * time.Second

// holdWithPtrace takes FreezeCgroup out of the CRIU options. Once CRIU has seized the process
// tree, it holds the rest of the cgroup with ptrace, except the session of the worker, and lets
// them go when the dump ends.
func holdWithPtrace(workerPID int) *criu_client.NotifyCallback {
	callback := &criu_client.NotifyCallback{Name: pjrt.PLUGIN_NAME}
	var cgroup string
	var held *ptrace.Held

	callback.InitializeDumpFunc = func(ctx context.Context, opts *criu_proto.CriuOpts) error {
		cgroup, held = opts.GetFreezeCgroup(), nil
		opts.FreezeCgroup = nil
		return nil
	}

	callback.QueryExtFilesFunc = func(ctx context.Context) ([]string, error) {
		if cgroup == "" {
			return nil, nil
		}
		self := os.Getpid()
		skip := func(pid int) bool {
			if pid == self {
				return true
			}
			sid, err := ptrace.Session(pid)
			return err != nil || sid == workerPID
		}
		var err error
		held, err = ptrace.Hold(func() ([]int, error) { return cgroups.Procs(cgroup) }, skip, HOLD_TIMEOUT)
		if err != nil {
			return nil, fmt.Errorf("failed to hold the processes outside the dumped tree in %s: %w", cgroup, err)
		}
		log.Debug().Str("cgroup", cgroup).Int("threads", held.Len()).Msg("holding the processes outside the dumped tree")
		return nil, nil
	}

	callback.FinalizeDumpFunc = func(ctx context.Context, opts *criu_proto.CriuOpts, criuErr error) error {
		if held != nil {
			held.Release()
		}
		return nil
	}

	return callback
}

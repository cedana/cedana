package gpu

// A GPU controller and its workers run in the cgroup of the application they serve (the
// controller moves itself there before spawning the application's first worker). The cgroup
// freezer would then freeze
// the very workers that do the GPU dump, so a GPU dump freezes the application with ptrace
// instead, which leaves them alone:
//
//   - CRIU seizes the application's process tree with ptrace, as it does without a freezer.
//   - Once it has, we hold the rest of the cgroup (processes outside that tree, like those of a
//     kubectl exec or an exec probe) with ptrace too, as the cgroup freezer would have, and let
//     them go when the dump ends.
//
// A ptrace-stop is invisible to the processes held: no SIGCHLD to their parent, no SIGCONT.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/cgroups"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/ptrace"
	"github.com/rs/zerolog"
)

const HOLD_TIMEOUT = 30 * time.Second

func (p *pool) freezeWithPtrace(callback *criu_client.NotifyCallback, id string, log zerolog.Logger) {
	initialize := callback.InitializeDumpFunc
	queryExtFiles := callback.QueryExtFilesFunc
	finalize := callback.FinalizeDumpFunc

	var cgroup string
	var held *ptrace.Held

	callback.InitializeDumpFunc = func(ctx context.Context, opts *criu_proto.CriuOpts) error {
		cgroup, held = "", nil

		if controller := p.Get(id); controller != nil && cgroups.Frozen(controller.PID) {
			return fmt.Errorf("the GPU controller is frozen, with its container: unfreeze it before dumping")
		}

		if opts.GetFreezeCgroup() != "" {
			cgroup = opts.GetFreezeCgroup()
			opts.FreezeCgroup = nil
			log.Debug().Str("cgroup", cgroup).Msg("freezing with ptrace instead of the cgroup freezer, which would freeze the GPU workers")
		}

		if initialize != nil {
			return initialize(ctx, opts)
		}
		return nil
	}

	callback.QueryExtFilesFunc = func(ctx context.Context) ([]string, error) {
		if cgroup != "" {
			sessions := p.controllerSessions()
			self := os.Getpid()
			skip := func(pid int) bool {
				if pid == self {
					return true
				}
				sid, err := ptrace.Session(pid)
				return err != nil || sessions[sid] || isController(sid)
			}

			var err error
			held, err = ptrace.Hold(func() ([]int, error) { return cgroups.Procs(cgroup) }, skip, HOLD_TIMEOUT)
			if err != nil {
				return nil, fmt.Errorf("failed to hold the processes outside the dumped tree in %s: %w", cgroup, err)
			}
			if n := held.Len(); n > 0 || held.Skipped() > 0 {
				log.Debug().Str("cgroup", cgroup).Int("threads", n).Int("skipped", held.Skipped()).Msg("holding the processes outside the dumped tree")
			}
		}

		if queryExtFiles != nil {
			return queryExtFiles(ctx)
		}
		return nil, nil
	}

	callback.FinalizeDumpFunc = func(ctx context.Context, opts *criu_proto.CriuOpts, criuErr error) error {
		if held != nil {
			held.Release()
		}
		if finalize != nil {
			return finalize(ctx, opts, criuErr)
		}
		return nil
	}
}

func (p *pool) controllerSessions() map[int]bool {
	sessions := map[int]bool{}
	p.Range(func(_, value any) bool {
		if c := value.(*controller); c.PID != 0 {
			sessions[int(c.PID)] = true
		}
		return true
	})
	return sessions
}

func isController(pid int) bool {
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	return err == nil && filepath.Base(exe) == CONTROLLER_PROCESS_NAME
}

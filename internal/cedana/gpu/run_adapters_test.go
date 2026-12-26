package gpu

import (
	"context"
	"os"
	"os/exec"
	"sync"
	"testing"

	"github.com/cedana/cedana/pkg/types"
)

type detaches struct {
	Manager
	pids []uint32
}

func (d *detaches) Detach(_ context.Context, pid uint32) error {
	d.pids = append(d.pids, pid)
	return nil
}

// A command that detaches from its container is done while the container goes on, which still needs its GPU
func TestDetachOnExit(t *testing.T) {
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	done := func() <-chan int {
		code := make(chan int)
		close(code)
		return code
	}
	for _, tc := range []struct {
		name       string
		pid        int
		serverless bool
		want       int
	}{
		{"the process is gone", gone.Process.Pid, true, 1},
		{"it goes on", os.Getpid(), true, 0},
		{"a daemon sees to it", gone.Process.Pid, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gpus, wg := &detaches{}, &sync.WaitGroup{}
			detachOnExit(t.Context(), types.Opts{Serverless: tc.serverless, WG: wg}, gpus, uint32(tc.pid), done)
			wg.Wait()
			if len(gpus.pids) != tc.want {
				t.Errorf("detached %v, want %d", gpus.pids, tc.want)
			}
		})
	}
}

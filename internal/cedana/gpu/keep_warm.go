package gpu

import (
	"context"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/cedana/cedana/pkg/plugins"
	"github.com/rs/zerolog/log"
)

// How long after the keep-warm process exits, or could not be started, before the next try
const KEEP_WARM_RETRY = 30 * time.Second

// KeepWarm keeps one GPU controller running in its keep-warm mode for the daemon's lifetime: a
// process that initializes the CUDA driver and holds it, so that a restore's workers do not pay
// the driver's first-use cost. Restarted when it exits, and started once the GPU plugin is
// installed if it is not yet.
func KeepWarm(lifetime context.Context, wg *sync.WaitGroup, plugins plugins.Manager) {
	wg.Go(func() {
		keepWarm(lifetime, KEEP_WARM_RETRY, func() string {
			if plugin := plugins.Get("gpu"); plugin.IsInstalled() {
				return plugin.BinaryPaths()[0]
			}
			return ""
		})
	})
}

// Runs binary() --keep-warm again and again until ctx is done, which terminates it. An empty
// binary is one that is not there yet.
func keepWarm(ctx context.Context, retry time.Duration, binary func() string) {
	// Pdeathsig fires when the thread that started the child exits, so stay on one
	runtime.LockOSThread()
	for ctx.Err() == nil {
		if path := binary(); path != "" {
			cmd := exec.CommandContext(ctx, path, "--keep-warm")
			cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
			cmd.WaitDelay = 5 * time.Second
			// A daemon that is killed outright never cancels ctx; the holder must not outlive it
			cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
			cmd.Stderr = newLogWriter("keep-warm")
			err := cmd.Run()
			if ctx.Err() != nil {
				return
			}
			log.Ctx(ctx).Warn().Err(err).Msg("GPU keep-warm process exited, restarting it")
		}
		select {
		case <-ctx.Done():
		case <-time.After(retry):
		}
	}
}

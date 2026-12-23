package cedana

import (
	"context"
	"fmt"
	"sync"

	"github.com/cedana/cedana/internal/cedana/gpu"
	"github.com/cedana/cedana/internal/cedana/streamer"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/keys"
	"github.com/cedana/cedana/pkg/logging"
	"github.com/cedana/cedana/pkg/metrics"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/version"
)

// Cedana implements all the capabilities that can be run without a server.
type Cedana struct {
	plugins plugins.Manager
	gpus    gpu.Manager

	wg       *sync.WaitGroup
	lifetime context.Context
	cancel   context.CancelFunc
	profile  func() *profiling.Data
}

func New(ctx context.Context, description ...any) (*Cedana, error) {
	logging.SetLevel(config.Global.LogLevelNoServer)
	wg := &sync.WaitGroup{}
	ctx, cancel := context.WithCancel(ctx)

	pluginManager := plugins.NewLocalManager()

	if config.Global.Metrics {
		metrics.Init(ctx, wg, "cedana", version.Version,
			metrics.ResourceAttributes(plugins.InstalledVersionAttributes(pluginManager))...)
	}

	ctx = metrics.WithLogger(ctx, metrics.OperationOf(ctx)...)

	// After the exporter is set up, or the root span is the no-op provider's, and lost. Always
	// timed, as the spans are the operation's trace; Profiling.Enabled only decides whether to show it.
	ctx, end := profiling.StartTiming(ctx, description...)
	stop := cancel
	cancel = func() { end(); stop() } // the root span ends before the exporter shuts down
	profile := sync.OnceValue(func() *profiling.Data {
		end()
		data, _ := ctx.Value(keys.PROFILING_CONTEXT_KEY).(*profiling.Data)
		profiling.Clean(data)
		profiling.Flatten(data)
		return data
	})

	gpuManager, err := gpu.NewSimpleManager(ctx, wg, pluginManager)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create GPU manager: %w", err)
	}

	return &Cedana{
		plugins:  pluginManager,
		gpus:     gpuManager,
		wg:       wg,
		lifetime: ctx,
		cancel:   cancel,
		profile:  profile,
	}, nil
}

// partRules are how what a plugin reports of its part of a dump must relate to this machine
var partRules = gpu.PartRules

// externalChecks are the health checks of the plugins released on their own, by plugin. Those
// loaded as Go plugins export theirs (features.HealthChecks).
func (c *Cedana) externalChecks() map[string][]types.Check {
	checks := gpu.Checks(c.gpus, c.plugins)
	checks["streamer"] = streamer.Checks(c.plugins)
	return checks
}

// Profile ends the operation, whose trace is then complete, and returns its profile. What it
// restored or runs may live on: that is waited for by Finalize.
func (c *Cedana) Profile() *profiling.Data {
	return c.profile()
}

func (c *Cedana) Finalize() *profiling.Data {
	c.cancel()
	data := c.Profile()
	c.wg.Wait()

	return data
}

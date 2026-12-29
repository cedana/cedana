package gpu

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"

	"buf.build/gen/go/cedana/cedana-gpu/protocolbuffers/go/gpu"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/types"
	"github.com/rs/zerolog/log"
)

// Implements a simple GPU manager that spawns GPU controllers on-demand
type ManagerSimple struct {
	controllers pool

	plugins   plugins.Manager
	syncState sync.Mutex    // Guards syncDone
	syncDone  chan struct{} // Closed when the running sync ends, nil when no sync runs
	wg        *sync.WaitGroup
}

// Instead of stacking up syncs, a caller that finds one running waits for it to end, or
// for its own context: a sync can wait on a controller's termination for a long time.
// Returns a done function when the caller must run the sync itself, nil after a wait.
func (m *ManagerSimple) waitOrStartSync(ctx context.Context) (done func(), err error) {
	m.syncState.Lock()
	if running := m.syncDone; running != nil {
		m.syncState.Unlock()
		select {
		case <-running:
			return nil, nil
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for the running GPU controller sync: %w", ctx.Err())
		}
	}
	ch := make(chan struct{})
	m.syncDone = ch
	m.syncState.Unlock()

	return func() {
		m.syncState.Lock()
		m.syncDone = nil
		m.syncState.Unlock()
		close(ch)
	}, nil
}

func NewSimpleManager(ctx context.Context, serverWg *sync.WaitGroup, plugins plugins.Manager) (*ManagerSimple, error) {
	return newSimpleManager(ctx, serverWg, plugins, false)
}

// With tailLogs, ships the log files of all GPU controllers it finds or spawns
func newSimpleManager(ctx context.Context, serverWg *sync.WaitGroup, plugins plugins.Manager, tailLogs bool) (*ManagerSimple, error) {
	manager := &ManagerSimple{
		plugins:     plugins,
		controllers: pool{tailLogs: tailLogs},
		wg:          serverWg,
	}

	err := manager.Sync(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to sync GPU controllers: %w", err)
	}

	return manager, nil
}

func (m *ManagerSimple) Attach(ctx context.Context, pid <-chan uint32) (id string, err error) {
	// Check if GPU plugin is installed
	var gpuPlugin *plugins.Plugin
	if gpuPlugin = m.plugins.Get("gpu"); !gpuPlugin.IsInstalled() {
		return "", fmt.Errorf("please install the GPU plugin to use GPU support")
	}
	binary := gpuPlugin.BinaryPaths()[0]

	if _, err := os.Stat(binary); err != nil {
		return "", err
	}

	start := time.Now()
	controller := m.controllers.Book(ctx)

	if controller == nil {
		controller, err = m.controllers.Spawn(ctx, binary)
		if err != nil {
			return "", err
		}
	}
	beginOperation(ctx, controller.ID, start)

	m.wg.Go(func() {
		ok := false
		select {
		case <-ctx.Done():
		case controller.AttachedPID, ok = <-pid:
		}

		if ok {
			var minors []int
			if allocated, set := ctx.Value(RUN_DEVICE_MINORS_CONTEXT_KEY).(*[]int); set {
				minors = *allocated
			}
			err = controller.Attach(context.WithoutCancel(ctx), controller.AttachedPID, minors...)
			if err != nil {
				log.Ctx(ctx).Debug().Err(err).Str("ID", controller.ID).Uint32("PID", controller.AttachedPID).Msg("failed to forcefully attach GPU controller (FORCE_ATTACH is true)")
				ok = false
			}
		}

		if !ok {
			log.Ctx(ctx).Debug().Str("ID", controller.ID).Msg("GPU attach cancelled")
			m.controllers.Terminate(context.WithoutCancel(ctx), controller.ID)
		} else {
			log.Ctx(ctx).Debug().Str("ID", controller.ID).Uint32("PID", controller.AttachedPID).Msg("attached GPU controller to process")
			controller.Booking.Unlock()
		}
	})

	return controller.ID, nil
}

func (m *ManagerSimple) Detach(ctx context.Context, pid uint32) error {
	controller := m.controllers.Find(pid)
	if controller == nil {
		return fmt.Errorf("no GPU controller found attached to PID %d", pid)
	}
	// The one who started the controller and the one who dumped its process may both do this. A daemon also
	// does it as it stops, when its context is over.
	ctx = context.WithoutCancel(ctx)
	waitCtx, cancel := context.WithTimeout(ctx, TERMINATE_TIMEOUT)
	defer cancel()
	_, err := controller.Booking.TryLockContext(waitCtx, 100*time.Millisecond)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // the other did
	}
	if err != nil {
		return fmt.Errorf("GPU controller attached to PID %d is busy: %w", pid, err)
	}
	m.controllers.Terminate(ctx, controller.ID)
	return nil
}

func (m *ManagerSimple) IsAttached(pid uint32) bool {
	return m.controllers.Find(pid) != nil
}

func (m *ManagerSimple) GetID(pid uint32) string {
	controller := m.controllers.Find(pid)
	if controller == nil {
		return ""
	}
	return controller.ID
}

func (m *ManagerSimple) Release(pid uint32) (version string, format uint32) {
	controller := m.controllers.Find(pid)
	if controller == nil || !controller.replaced() {
		return "", 0
	}
	format, _ = plugins.BinaryFormat(controller.binary())
	return plugins.BinaryVersion(controller.binary()), format
}

func (m *ManagerSimple) Sync(ctx context.Context) error {
	done, err := m.waitOrStartSync(ctx)
	if err != nil || done == nil {
		return err
	}
	defer done()

	return m.controllers.Sync(ctx)
}

// Where the NVIDIA driver lists the node's GPUs, one entry each
var NVIDIA_GPUS = "/proc/driver/nvidia/gpus"

func (m *ManagerSimple) Checks() []types.Check {
	check := func(ctx context.Context) []*daemon.HealthCheckComponent {
		statusComponent := &daemon.HealthCheckComponent{Name: "status"}

		// Check if GPU plugin is installed
		var gpuPlugin *plugins.Plugin
		if gpuPlugin = m.plugins.Get("gpu"); !gpuPlugin.IsInstalled() {
			statusComponent.Data = "missing"
			statusComponent.Errors = append(statusComponent.Errors, "Please install the GPU plugin to use GPU support.")
			return []*daemon.HealthCheckComponent{statusComponent}
		}
		// The helper installs the plugin on every node, GPU or not
		if gpus, _ := os.ReadDir(NVIDIA_GPUS); len(gpus) == 0 {
			statusComponent.Data = "no NVIDIA GPU on this node"
			return []*daemon.HealthCheckComponent{statusComponent}
		}
		binary := gpuPlugin.BinaryPaths()[0]
		if _, err := os.Stat(binary); err != nil {
			statusComponent.Data = "invalid"
			statusComponent.Errors = append(statusComponent.Errors, fmt.Sprintf("Invalid binary: %v. Try reinstalling plugin.", err))
			return []*daemon.HealthCheckComponent{statusComponent}
		}

		return m.controllers.Check(binary)(ctx)
	}

	return []types.Check{check}
}

func (m *ManagerSimple) CRIUCallback(id string) *criu.NotifyCallback {
	return m.controllers.CRIUCallback(id)
}

func (m *ManagerSimple) Freeze(ctx context.Context, pid uint32) error {
	controller := m.controllers.Find(pid)
	if controller == nil {
		return fmt.Errorf("no GPU controller found attached to PID %d", pid)
	}
	if cgroupFrozen(controller.PID) {
		return fmt.Errorf("the GPU controller for PID %d is already frozen, with its container", pid)
	}

	_, err := controller.Freeze(ctx, &gpu.FreezeReq{})
	return err
}

func (m *ManagerSimple) Unfreeze(ctx context.Context, pid uint32) error {
	controller := m.controllers.Find(pid)
	if controller == nil {
		return fmt.Errorf("no GPU controller found attached to PID %d", pid)
	}
	if cgroupFrozen(controller.PID) {
		return fmt.Errorf("the GPU controller for PID %d is still frozen, with its container", pid)
	}

	_, err := controller.Unfreeze(ctx, &gpu.UnfreezeReq{})
	return err
}

package cmd

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/metrics"
	"github.com/cedana/cedana/pkg/script"
	"github.com/cedana/cedana/pkg/version"
	slurmscripts "github.com/cedana/cedana/plugins/slurm/scripts"
	"github.com/cedana/cedana/scripts"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

const (
	slurmNodeRoleEnv        = "CEDANA_SLURM_NODE_ROLE"
	slurmNodeRoleController = "controller"
	slurmNodeRoleWorker     = "worker"
	slurmNodeRoleLogin      = "login"
	outerSetupLockedEnv     = "CEDANA_SETUP_LOCKED"
)

var (
	setupNodeRole       string
	destroyNodeRole     string
	outerSetupLockPath  = "/run/cedana/apptainer-setup.lock"
	outerSetupLockWait  = 30 * time.Second
)

// acquireOuterSetupLock serializes cedana slurm setup/destroy transactions against
// concurrent cedana-slurm setup/cleanup/install-release invocations on the node.
// Must be acquired BEFORE ResetService or any filesystem mutations; returns a release
// closure and sets CEDANA_SETUP_LOCKED=1 for child scripts.
func acquireOuterSetupLock() (func(), error) {
	if os.Getenv(outerSetupLockedEnv) == "1" {
		return func() {}, nil
	}
	if err := os.MkdirAll(filepath.Dir(outerSetupLockPath), 0o755); err != nil {
		return nil, fmt.Errorf("create setup lock directory: %w", err)
	}
	fd, err := syscall.Open(outerSetupLockPath, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open setup lock %s: %w", outerSetupLockPath, err)
	}
	deadline := time.Now().Add(outerSetupLockWait)
	for {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = syscall.Close(fd)
			return nil, fmt.Errorf("flock %s: %w", outerSetupLockPath, err)
		}
		if time.Now().After(deadline) {
			_ = syscall.Close(fd)
			return nil, fmt.Errorf("timed out after %s waiting for setup lock %s (another setup/destroy transaction is active)", outerSetupLockWait, outerSetupLockPath)
		}
		time.Sleep(50 * time.Millisecond)
	}
	prevLocked, hadPrev := os.LookupEnv(outerSetupLockedEnv)
	_ = os.Setenv(outerSetupLockedEnv, "1")
	return func() {
		if hadPrev {
			_ = os.Setenv(outerSetupLockedEnv, prevLocked)
		} else {
			_ = os.Unsetenv(outerSetupLockedEnv)
		}
		_ = unix.Flock(fd, unix.LOCK_UN)
		_ = syscall.Close(fd)
	}, nil
}

func init() {
	setupCmd.Flags().StringVar(&setupNodeRole, "node-role", "",
		"SLURM node role: controller, worker or login")
	destroyCmd.Flags().StringVar(&destroyNodeRole, "node-role", "",
		"SLURM node role: controller, worker or login")

	HelperCmd.AddCommand(setupCmd)
	HelperCmd.AddCommand(destroyCmd)

	script.Source(scripts.Utils)
}

var HelperCmd = &cobra.Command{
	Use:   "slurm",
	Short: "Helper for setting up and running in Slurm",
	Args:  cobra.ExactArgs(1),
}

var setupCmd = &cobra.Command{
	Use:   "setup",
	Short: "Setup and start cedana on host",
	RunE: func(cmd *cobra.Command, args []string) (err error) {
		ctx, cancel := context.WithCancel(cmd.Context())
		wg := &sync.WaitGroup{}

		defer func() {
			cancel()
			wg.Wait()
		}()

		nodeRole, err := resolveSlurmNodeRole(setupNodeRole)
		if err != nil {
			return err
		}
		if err := os.Setenv(slurmNodeRoleEnv, nodeRole); err != nil {
			return fmt.Errorf("failed to set %s: %w", slurmNodeRoleEnv, err)
		}

		// Acquire outer transaction lock BEFORE ResetService or any mutations.
		unlock, err := acquireOuterSetupLock()
		if err != nil {
			return fmt.Errorf("setup aborted before service reset: %w", err)
		}
		defer unlock()

		if config.Global.Metrics {
			metrics.Init(ctx, wg, "cedana-slurm", version.Version)
		}

		setupCtx := log.With().Str("operation", "setup").Logger().Level(zerolog.DebugLevel).WithContext(ctx)
		if nodeRole == slurmNodeRoleLogin {
			// A login node runs no daemon: it only needs the plugin that sbatch loads
			err = script.Run(setupCtx, slurmscripts.InstallPlugins)
		} else {
			err = script.Run(
				setupCtx,
				scripts.ResetService,
				scripts.InstallDeps,
				slurmscripts.Install,
				slurmscripts.InstallPlugins,
				scripts.ConfigureShm,
				scripts.InstallService,
			)
		}
		if err != nil {
			log.Error().Err(err).Msg("failed to setup daemon")
			return fmt.Errorf("error setting up host: %w", err)
		}

		return nil
	},
}

// destroyScripts are run in order, stopping at the first failure. Cleanup is the step that
// may refuse, so it must come before ResetService, which stops and removes the service.
var destroyScripts = []string{
	slurmscripts.Cleanup,
	scripts.ResetService,
	slurmscripts.Uninstall,
}

var destroyCmd = &cobra.Command{
	Use:   "destroy",
	Short: "Destroy and cleanup cedana on host",
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := context.WithCancel(cmd.Context())
		wg := &sync.WaitGroup{}

		defer func() {
			cancel()
			wg.Wait()
		}()

		// Acquire outer transaction lock BEFORE cleanup, ResetService or uninstall mutations.
		unlock, err := acquireOuterSetupLock()
		if err != nil {
			return fmt.Errorf("destroy aborted before cleanup: %w", err)
		}
		defer unlock()

		if config.Global.Metrics {
			metrics.Init(ctx, wg, "cedana-helper", version.Version)
		}

		err = script.Run(
			log.With().Str("operation", "destroy").Logger().Level(zerolog.DebugLevel).WithContext(ctx),
			destroyScripts...,
		)
		if err != nil {
			log.Error().Err(err).Msg("failed to uninstall cedana")
			return fmt.Errorf("error uninstalling: %w", err)
		}

		return nil
	},
}

// resolveSlurmNodeRole picks the role from the flag, falling back to the env
func resolveSlurmNodeRole(flagValue string) (string, error) {
	role := strings.TrimSpace(flagValue)
	if role == "" {
		role = os.Getenv(slurmNodeRoleEnv)
	}
	if role == "" {
		return "", fmt.Errorf(
			"SLURM node role is required: pass --node-role %q, %q or %q, or set %s",
			slurmNodeRoleController, slurmNodeRoleWorker, slurmNodeRoleLogin, slurmNodeRoleEnv,
		)
	}
	switch strings.ToLower(role) {
	case slurmNodeRoleController:
		return slurmNodeRoleController, nil
	case slurmNodeRoleWorker, "compute":
		return slurmNodeRoleWorker, nil
	case slurmNodeRoleLogin:
		return slurmNodeRoleLogin, nil
	default:
		return "", fmt.Errorf(
			"invalid --node-role %q: must be one of %q, %q or %q",
			role, slurmNodeRoleController, slurmNodeRoleWorker, slurmNodeRoleLogin,
		)
	}
}

package cmd

import (
	"context"
	"fmt"
	"math"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/internal/cedana"
	"github.com/cedana/cedana/pkg/client"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/flags"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

func init() {
	daemonCmd.AddCommand(startDaemonCmd)
	daemonCmd.AddCommand(checkDaemonCmd)

	// Add flags
	checkDaemonCmd.PersistentFlags().
		BoolP(flags.FullFlag.Full, flags.FullFlag.Short, false, "perform a full check (including plugins)")
	checkDaemonCmd.PersistentFlags().
		Bool(flags.PingFlag.Full, false, "only check that the daemon is serving (e.g. for liveness probes)")
	checkDaemonCmd.MarkFlagsMutuallyExclusive(flags.FullFlag.Full, flags.PingFlag.Full)
}

var daemonCmd = &cobra.Command{
	Use:   "daemon",
	Short: "Manage the daemon",
}

var startDaemonCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the daemon",
	RunE: func(cmd *cobra.Command, args []string) error {
		if !utils.IsRootUser() {
			return fmt.Errorf("daemon must be run as root")
		}

		// What the daemon was started with open is not for the processes it starts
		if err := unix.CloseRange(3, math.MaxUint32, unix.CLOSE_RANGE_CLOEXEC); err != nil {
			return fmt.Errorf("failed to keep open files from jobs: %w", err)
		}

		ctx, cancel := context.WithCancel(cmd.Context())
		defer cancel()

		log.Info().Str("version", rootCmd.Version).Msg("starting daemon")

		server, err := cedana.NewServer(ctx, &cedana.ServeOpts{
			Address:  config.Global.Address,
			Protocol: config.Global.Protocol,
			Version:  cmd.Version,
		})
		if err != nil {
			log.Error().Err(err).Msgf("stopping daemon")
			return fmt.Errorf("failed to create server: %w", err)
		}

		err = server.Launch(ctx)
		if err != nil {
			log.Error().Err(err).Msgf("stopping daemon")
			return err
		}

		return nil
	},
}

var checkDaemonCmd = &cobra.Command{
	Use:   "check",
	Short: "Health check the daemon",
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()

		client, err := client.New(config.Global.Address, config.Global.Protocol)
		if err != nil {
			return fmt.Errorf("failed to create client: %v", err)
		}

		full, _ := cmd.Flags().GetBool(flags.FullFlag.Full)
		ping, _ := cmd.Flags().GetBool(flags.PingFlag.Full)

		serving, err := client.HealthCheckConnection(ctx)
		if err != nil {
			return fmt.Errorf("failed to connect to daemon: %v", err)
		}

		if ping {
			if !serving {
				return fmt.Errorf("daemon is not serving")
			}
			return nil
		}

		resp, err := client.HealthCheck(ctx, &daemon.HealthCheckReq{Full: full})
		if err != nil {
			return err
		}

		return PrintHealthCheckResults(resp.GetResults())
	},
}

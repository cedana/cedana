package cmd

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/cedana/cedana/internal/cedana/gpu"
	"github.com/cedana/cedana/internal/machine"
	"github.com/cedana/cedana/pkg/client"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/door"
	"github.com/cedana/cedana/pkg/helper"
	"github.com/cedana/cedana/pkg/metrics"
	"github.com/cedana/cedana/pkg/restorereport"
	"github.com/cedana/cedana/pkg/script"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/cedana/cedana/pkg/version"
	"github.com/cedana/cedana/scripts"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
)

const (
	// Where the machine's spoke serves, on the same machine (cedana-spoke --platform=machine).
	MACHINE_SPOKE          = "localhost:8091"
	MACHINE_SPOKE_DOOR     = "localhost:8443"
	MACHINE_SPOKE_CA       = "/var/lib/cedana-spoke/ca.crt"
	MACHINE_SESSION_SOCKET = "/run/cedana/spoke.sock"
)

var (
	machineNode          string
	machineSpoke         string
	machineSpokeDoor     string
	machineSpokeCA       string
	machineSessionSocket string
)

func init() {
	machineHelperCmd.Flags().StringVar(&machineNode, "node", "", "this machine's name (default: its host name, as the spoke has it)")
	machineHelperCmd.Flags().StringVar(&machineSpoke, "spoke", MACHINE_SPOKE, "the spoke's gRPC address")
	machineHelperCmd.Flags().StringVar(&machineSpokeDoor, "spoke-door", MACHINE_SPOKE_DOOR, "the spoke's door to Cedana Cloud and its telemetry")
	machineHelperCmd.Flags().StringVar(&machineSpokeCA, "spoke-ca", MACHINE_SPOKE_CA, "the CA certificate the spoke's is signed by, in the spoke's data directory")
	machineCmd.PersistentFlags().StringVar(&machineSessionSocket, "session-socket", MACHINE_SESSION_SOCKET, "the spoke's Unix socket, on which a user signs in")
	machineCmd.AddCommand(machineHelperCmd)
	machineCmd.AddCommand(machineSetupCmd)
	machineCmd.AddCommand(machineSessionCmd)
	rootCmd.AddCommand(machineCmd)
}

var machineCmd = &cobra.Command{
	Use:   "machine",
	Short: "Use this machine as a cluster of one node, with its own spoke",
}

var machineSessionCmd = &cobra.Command{
	Use:   "session",
	Short: "Print a 12-hour session for the spoke, as you: to sign in to its UI or call its API",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		token, _, err := machine.SignIn(cmd.Context(), machineSessionSocket)
		if err != nil {
			return err
		}
		fmt.Println(token)
		return nil
	},
}

// machineSetupCmd installs and starts the daemon's service, once the helper serves the spoke's door
// it reaches Cedana Cloud through.
var machineSetupCmd = &cobra.Command{
	Use:   "setup",
	Short: "Install the daemon's dependencies and start it as a service, for the machine's spoke",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if !utils.IsRootUser() {
			return fmt.Errorf("setup must be run as root")
		}
		script.Source(scripts.Utils)
		return script.Run(
			log.With().Str("operation", "setup").Logger().Level(zerolog.DebugLevel).WithContext(cmd.Context()),
			scripts.ResetService,
			scripts.InstallDeps,
			scripts.ConfigureShm,
			scripts.InstallService,
		)
	},
}

var machineHelperCmd = &cobra.Command{
	Use:   "helper",
	Short: "Connect this machine to its spoke, and checkpoint the daemon's jobs it asks for",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if !utils.IsRootUser() {
			return fmt.Errorf("the helper must be run as root")
		}
		ctx, cancel := context.WithCancel(cmd.Context())
		wg := &sync.WaitGroup{}
		defer wg.Wait()
		defer cancel()
		node := machineNode
		if node == "" {
			host, err := os.Hostname()
			if err != nil {
				return err
			}
			node = host
		}
		session := &machine.Session{Socket: machineSessionSocket}
		doorServer, err := serveMachineDoor(session)
		if err != nil {
			return fmt.Errorf("serve the spoke's door to the daemon: %w", err)
		}
		// Without its door, a machine that is no cluster any more can log in by itself (cedana login)
		defer os.Remove(config.Global.Door)
		defer doorServer.Close()
		if config.Global.Metrics { // its logs and traces go through the door it serves
			metrics.Init(ctx, wg, "cedana-helper", version.Version)
		}

		daemon, err := client.New(config.Global.Address, config.Global.Protocol)
		if err != nil {
			return fmt.Errorf("the daemon's client: %w", err)
		}
		defer daemon.Close()
		h := &helper.Helper{
			Daemon: daemon, Node: node, Dumper: &machine.Jobs{Daemon: daemon, Node: node},
			RestoreReports: restorereport.Dir, Credentials: session, GPUs: gpu.Devices,
		}
		wg.Go(func() { h.Restores(ctx) })
		log.Info().Str("node", node).Str("spoke", machineSpoke).Msg("helper started")
		h.Supervise(ctx, machineSpoke, machineSpokeCA)
		return nil
	},
}

// serveMachineDoor serves the spoke's door to what runs on the machine (the daemon, plugin
// installs), which hold no credential of their own: the helper sends its session.
func serveMachineDoor(session *machine.Session) (*http.Server, error) {
	listener, err := door.Listen(config.Global.Door)
	if err != nil {
		return nil, err
	}
	credential := func() (string, error) { return session.Token(context.Background()) }
	server := &http.Server{
		Handler:           helper.Door(machineSpokeDoor, machineSpokeCA, credential, session.Refused),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go server.Serve(listener)
	return server, nil
}

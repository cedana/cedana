package cmd

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/cedana/cedana/internal/machine"
	"github.com/cedana/cedana/pkg/client"
	"github.com/cedana/cedana/pkg/config"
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
	// Where the helper serves the spoke's door to the daemon, and the token the daemon reaches it
	// with (from helper.DOOR_ENV, which its service reads).
	MACHINE_DOOR            = "127.0.0.1:7373"
	MACHINE_DOOR_TOKEN_PATH = "/etc/cedana/door-token"
)

var (
	machineNode          string
	machineSpoke         string
	machineSpokeDoor     string
	machineSpokeCA       string
	machineSessionSocket string
	machineDoor          string
)

func init() {
	machineHelperCmd.Flags().StringVar(&machineNode, "node", "", "this machine's name (default: its host name, as the spoke has it)")
	machineHelperCmd.Flags().StringVar(&machineSpoke, "spoke", MACHINE_SPOKE, "the spoke's gRPC address")
	machineHelperCmd.Flags().StringVar(&machineSpokeDoor, "spoke-door", MACHINE_SPOKE_DOOR, "the spoke's door to Cedana Cloud and its telemetry")
	machineHelperCmd.Flags().StringVar(&machineSpokeCA, "spoke-ca", MACHINE_SPOKE_CA, "the CA certificate the spoke's is signed by, in the spoke's data directory")
	machineHelperCmd.Flags().StringVar(&machineDoor, "door", MACHINE_DOOR, "address the spoke's door is served on to the daemon")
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
// it reaches Cedana Cloud through (the service reads its door.env).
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
		door, err := serveMachineDoor(session)
		if err != nil {
			return fmt.Errorf("serve the spoke's door to the daemon: %w", err)
		}
		defer door.Close()
		if config.Global.Metrics { // its logs and traces go through the door it serves
			config.Global.Connection = helper.DoorConnection(helper.DOOR_ENV)
			metrics.Init(ctx, wg, "cedana-helper", version.Version)
		}

		daemon, err := client.New(config.Global.Address, config.Global.Protocol)
		if err != nil {
			return fmt.Errorf("the daemon's client: %w", err)
		}
		defer daemon.Close()
		h := &helper.Helper{
			Daemon: daemon, Node: node, Dumper: &machine.Jobs{Daemon: daemon, Node: node},
			RestoreReports: restorereport.Dir, Credentials: session,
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
	token, err := helper.DoorToken(MACHINE_DOOR_TOKEN_PATH)
	if err != nil {
		return nil, fmt.Errorf("keep the door's token: %w", err)
	}
	env := fmt.Sprintf("CEDANA_CONNECTION_URL=http://%s\nCEDANA_CONNECTION_AUTH_TOKEN=%s\n", machineDoor, token)
	if err := writePrivate(helper.DOOR_ENV, []byte(env)); err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", machineDoor)
	if err != nil {
		return nil, err
	}
	credential := func() (string, error) { return session.Token(context.Background()) }
	door := &http.Server{
		Handler:           helper.Door(machineSpokeDoor, machineSpokeCA, credential, session.Refused, token),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go door.Serve(listener)
	return door, nil
}

// writePrivate writes a file only root reads, whole or not at all.
func writePrivate(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil { // an old tmp keeps its mode
		return err
	}
	return os.Rename(tmp, path)
}

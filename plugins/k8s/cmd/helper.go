package cmd

import (
	"bufio"
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cedana/cedana/pkg/client"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/helper"
	"github.com/cedana/cedana/pkg/metrics"
	"github.com/cedana/cedana/pkg/script"
	"github.com/cedana/cedana/pkg/version"
	k8s_helper "github.com/cedana/cedana/plugins/k8s/internal/helper"
	k8scripts "github.com/cedana/cedana/plugins/k8s/scripts"
	"github.com/cedana/cedana/scripts"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
)

const DAEMON_LOG_PATH = "/host/var/log/cedana-daemon.log"

var containerdAddress = "/run/containerd/containerd.sock"

var cedana *client.Client

func init() {
	HelperCmd.AddCommand(setupCmd)
	HelperCmd.AddCommand(destroyCmd)
	if addr := os.Getenv("CONTAINERD_ADDRESS"); addr != "" {
		containerdAddress = addr
	}

	script.Source(scripts.Utils)
}

var HelperCmd = &cobra.Command{
	Use:   "k8s",
	Short: "Helper for setting up and running in Kubernetes",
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

		if config.Global.K8s.Spoke != "" {
			door, err := serveDoor(ctx)
			if err != nil {
				return fmt.Errorf("serve the spoke's door on the node: %w", err)
			}
			defer door.Close()
		}

		if config.Global.Metrics {
			metrics.Init(ctx, wg, "cedana-helper", version.Version)
		}

		restorePodIdentityEnv, err := prepareHostPodIdentityEnvironment()
		if err != nil {
			return fmt.Errorf("prepare EKS Pod Identity for host daemon: %w", err)
		}
		defer restorePodIdentityEnv()

		// Without k8s.install_deps, no package changes on the host: install-deps.sh only reports what's missing
		if err := os.Setenv("CEDANA_INSTALL_DEPS", strconv.FormatBool(config.Global.K8s.InstallDeps)); err != nil {
			return fmt.Errorf("failed to set CEDANA_INSTALL_DEPS: %w", err)
		}

		// The release a node was moved to stays across helper restarts; one whose cedana can't be
		// fetched now gives way to the install's, and the spoke moves the node again later.
		kept := keptRelease()
		if kept != nil {
			if err := fetchCedana(ctx, kept.GetVersion()); err != nil {
				log.Warn().Err(err).Str("release", kept.GetVersion()).Msg("the release this node ran can't be installed now: installing the install's own")
				kept = nil
				if err := os.Remove(RELEASE_PATH); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
		}
		if err := useRelease(kept); err != nil {
			return err
		}

		steps := append([]string{
			script.Chroot("/host", scripts.ResetService),
			script.Chroot("/host", scripts.InstallDeps),
		}, installSteps()...)
		err = script.Run(
			log.With().Str("operation", "setup").Logger().Level(zerolog.DebugLevel).WithContext(ctx),
			append(steps,
				script.Chroot("/host", k8scripts.ConfigureContainerd),
				script.Chroot("/host", k8scripts.ConfigureKubelet),
				script.Chroot("/host", k8scripts.ConfigureSysctl),
				script.Chroot("/host", scripts.ConfigureShm),
				script.Chroot("/host", scripts.InstallService),
			)...,
		)
		if err != nil {
			log.Error().Err(err).Msg("failed to setup daemon")
			return fmt.Errorf("error setting up host: %w", err)
		}

		cedana, err = client.New(config.Global.Address, config.Global.Protocol)
		if err != nil {
			log.Error().Err(err).Msg("failed to create client")
			return fmt.Errorf("error creating client: %w", err)
		}
		defer cedana.Close()

		runHelper(ctx)

		return nil
	},
}

// serveDoor serves the spoke's door on the node (see helper.Door), and makes it the connection of
// this process and of what setup installs and starts: the plugin install and the host's config
// take it from the environment. Returns once the spoke answers through it, as setup needs the door.
func serveDoor(ctx context.Context) (*http.Server, error) {
	host, _, err := net.SplitHostPort(config.Global.K8s.Spoke)
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", config.Global.K8s.Door)
	if err != nil {
		return nil, err
	}
	token, err := helper.DoorToken(k8s_helper.DOOR_TOKEN_PATH)
	if err != nil {
		listener.Close()
		return nil, fmt.Errorf("keep the door's token: %w", err)
	}
	door := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: helper.Door(net.JoinHostPort(host, config.Global.K8s.SpokeDoorPort), config.Global.K8s.SpokeCA, k8s_helper.PodToken, nil, token)}
	go door.Serve(listener)

	config.Global.Connection.URL = "http://" + config.Global.K8s.Door
	config.Global.Connection.AuthToken = token
	os.Setenv("CEDANA_CONNECTION_URL", config.Global.Connection.URL)
	os.Setenv("CEDANA_CONNECTION_AUTH_TOKEN", token)

	// The spoke's CA reaches a new helper's volume a minute or two after it starts
	for {
		if _, err := os.Stat(config.Global.K8s.SpokeCA); err == nil {
			break
		}
		log.Info().Str("path", config.Global.K8s.SpokeCA).Msg("waiting for the spoke's CA certificate")
		select {
		case <-ctx.Done():
			door.Close()
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}

	// A spoke restarting with the helper (an install or upgrade), or still enrolling its cluster,
	// would leave setup without the registry, keeping the plugins the node has. Past SPOKE_WAIT,
	// or once the spoke says it has no registry to offer, setup goes on with those.
	for deadline := time.Now().Add(SPOKE_WAIT); ; {
		wait, reason := askSpoke(ctx)
		if !wait || time.Now().After(deadline) {
			if reason != "" {
				log.Warn().Str("reason", reason).Msg("no registry from the spoke: installing what this node and the spoke have")
			}
			break
		}
		log.Info().Str("reason", reason).Msg("waiting for the spoke to answer")
		select {
		case <-ctx.Done():
			door.Close()
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return door, nil
}

// How long setup waits for the spoke before installing without its registry.
const SPOKE_WAIT = 5 * time.Minute

// askSpoke asks the spoke for a registry listing through the door. wait is whether asking again soon
// may go better: the door can't reach the spoke (502), or the spoke says when to (Retry-After: its
// cluster is being enrolled). reason is why there is no listing, empty when there is one.
func askSpoke(ctx context.Context) (wait bool, reason string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, config.Global.Connection.URL+"/v1/registry/binaries", nil)
	if err != nil {
		return false, err.Error()
	}
	req.Header.Set("Authorization", "Bearer "+config.Global.Connection.AuthToken)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return true, err.Error()
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return false, ""
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	reason = strings.TrimSpace(string(body))
	if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout {
		return true, cmp.Or(reason, "the spoke is not reached")
	}
	return resp.Header.Get("Retry-After") != "", cmp.Or(reason, resp.Status)
}

// prepareHostPodIdentityEnvironment translates the projected token's
// container path to the same file under the host kubelet volume. The setup
// command is about to chroot and start a host systemd service, where the
// container-only /var/run/secrets path does not exist.
func prepareHostPodIdentityEnvironment() (restore func(), err error) {
	restore = func() {}
	if config.Global.AWS.CredentialsMode != "eksPodIdentity" {
		return restore, nil
	}

	const tokenEnv = "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"
	tokenPath := os.Getenv(tokenEnv)
	if tokenPath == "" {
		return restore, fmt.Errorf("%s is not set", tokenEnv)
	}
	tokenInfo, err := os.Stat(tokenPath)
	if err != nil {
		return restore, fmt.Errorf("stat projected token: %w", err)
	}

	pattern := "/host/var/lib/kubelet/pods/*/volumes/kubernetes.io~projected/eks-pod-identity-token/eks-pod-identity-token"
	candidates, err := filepath.Glob(pattern)
	if err != nil {
		return restore, fmt.Errorf("find host projected tokens: %w", err)
	}
	for _, candidate := range candidates {
		candidateInfo, statErr := os.Stat(candidate)
		if statErr != nil || !os.SameFile(tokenInfo, candidateInfo) {
			continue
		}

		hostPath := strings.TrimPrefix(candidate, "/host")
		if err := os.Setenv(tokenEnv, hostPath); err != nil {
			return restore, fmt.Errorf("set host token path: %w", err)
		}
		return func() {
			_ = os.Setenv(tokenEnv, tokenPath)
		}, nil
	}

	return restore, fmt.Errorf("could not map projected token %q to a host kubelet volume", tokenPath)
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

		if config.Global.Metrics {
			metrics.Init(ctx, wg, "cedana-helper", version.Version)
		}

		err := script.Run(
			log.With().Str("operation", "destroy").Logger().Level(zerolog.DebugLevel).WithContext(ctx),
			script.Chroot("/host", scripts.ResetService),
			k8scripts.Uninstall,
		)
		if err != nil {
			log.Error().Err(err).Msg("failed to uninstall cedana")
			return fmt.Errorf("error uninstalling: %w", err)
		}

		return nil
	},
}

// runHelper blocks until ctx is done, then stops the daemon on the host.
// Spoke connection and log tailing failures are retried, never fatal: the helper
// exiting would restart the pod, which re-runs setup and stops the daemon on
// every restart, taking down cedana on the node for something only requests
// through the spoke depend on.
func runHelper(ctx context.Context) {
	log.Info().Str("spoke", config.Global.K8s.Spoke).Msgf("starting helper")

	wg := &sync.WaitGroup{}
	wg.Go(func() { superviseHelper(ctx) })
	wg.Go(func() { tailDaemonLogs(ctx) })

	<-ctx.Done()
	log.Info().Err(ctx.Err()).Msg("stopping daemon")

	err := script.Run(context.WithoutCancel(ctx), script.Chroot("/host", scripts.ResetService))
	if err != nil {
		log.Error().Err(err).Msg("error stopping daemon")
	}

	wg.Wait()
}

// superviseHelper keeps this node connected to its cluster's spoke until ctx is done.
func superviseHelper(ctx context.Context) {
	if config.Global.K8s.Spoke == "" {
		log.Warn().Msg("no spoke configured (k8s.spoke): this node takes no checkpoint requests")
		return
	}
	h, err := k8s_helper.New(cedana, containerdAddress)
	if err != nil {
		log.Error().Err(err).Msg("this node's name is not known: it takes no checkpoint requests")
		return
	}
	h.Upgrade = upgrade
	h.Release = func() string { return keptRelease().GetVersion() }
	go h.Restores(ctx)
	h.Supervise(ctx, config.Global.K8s.Spoke, config.Global.K8s.SpokeCA)
}

// tailDaemonLogs prints the daemon's logs until ctx is done, reopening the
// log file if it is missing or unreadable.
func tailDaemonLogs(ctx context.Context) {
	for {
		err := tailFile(ctx, DAEMON_LOG_PATH)
		if ctx.Err() != nil {
			return
		}
		log.Error().Err(err).Msg("failed to read daemon logs, retrying")
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func tailFile(ctx context.Context, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	reader := bufio.NewReader(file)
	for ctx.Err() == nil {
		line, err := reader.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				select {
				case <-ctx.Done():
				case <-time.After(1 * time.Second):
				}
				continue
			}
			return err
		}
		trimmed := strings.TrimSpace(line)
		if len(trimmed) > 0 {
			// we don't use the log function as the logs should have their own timing data
			fmt.Println(trimmed)
		}
	}
	return nil
}

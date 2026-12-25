package cedana

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"buf.build/gen/go/cedana/cedana/grpc/go/daemon/daemongrpc"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/internal/cedana/gpu"
	"github.com/cedana/cedana/internal/cedana/job"
	"github.com/cedana/cedana/internal/db"
	"github.com/cedana/cedana/pkg/channel"
	"github.com/cedana/cedana/pkg/client"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/logging"
	"github.com/cedana/cedana/pkg/metrics"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/signing"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/cedana/cedana/pkg/version"
	"github.com/mdlayher/vsock"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
)

// Server is the main server struct that holds all the components of the Cedana server.
type Server struct {
	Cedana

	grpcServer   *grpc.Server
	healthServer *health.Server
	listener     net.Listener

	// fdStore stores a map of fds used for clh kata restores to persist network fds and send them
	// to the appropriate clh vm api
	fdStore sync.Map
	jobs    job.Manager
	db      db.DB

	host    *daemon.Host
	version string

	daemongrpc.UnimplementedDaemonServer
}

type ServeOpts struct {
	Address  string
	Protocol string
	Version  string
}

func NewServer(ctx context.Context, opts *ServeOpts) (server *Server, err error) {
	wg := &sync.WaitGroup{}

	pluginManager := plugins.NewLocalManager()

	if config.Global.Metrics {
		// Installed plugin versions are attached as resource attributes so that
		// every log line carries them alongside service.version.
		metrics.Init(ctx, wg, "cedana", version.Version,
			metrics.ResourceAttributes(plugins.InstalledVersionAttributes(pluginManager))...)
	}

	host, err := utils.GetHost(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get host info: %w", err)
	}

	database, err := db.NewSqliteDB(ctx, config.Global.DB.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to create local sqlite db: %w", err)
	}

	err = database.PutHost(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("failed to put host info: %w", err)
	}

	gpuPoolSize := config.Global.GPU.PoolSize
	gpuManager, err := gpu.NewPoolManager(ctx, wg, gpuPoolSize, pluginManager)
	if err != nil {
		return nil, fmt.Errorf("failed to create GPU manager: %w", err)
	}
	if config.Global.GPU.KeepWarm {
		gpu.KeepWarm(ctx, wg, pluginManager)
	}

	jobManager, err := job.NewManagerLazy(ctx, wg, host, pluginManager, gpu.Jobs{Manager: gpuManager}, database)
	if err != nil {
		return nil, fmt.Errorf("failed to create job manager: %w", err)
	}

	if path := config.Global.Checkpoint.SigningKey; path != "" {
		// Not fatal: restores go on, and a dump loads the key itself and fails without it
		if created, err := signing.CreateKey(path); err != nil {
			log.Ctx(ctx).Error().Err(err).Str("path", path).Msg("cannot sign checkpoints: every dump will fail")
		} else if created {
			log.Ctx(ctx).Info().Str("path", path).Str("public_key", path+".pub").Msg("created the checkpoint signing key; copy the public key to the nodes that restore, to where their checkpoint.trusted_keys says")
		}
	}

	server = &Server{
		Cedana: Cedana{
			gpus:     gpuManager,
			plugins:  pluginManager,
			wg:       wg,
			lifetime: ctx,
		},
		healthServer: health.NewServer(),
		db:           database,
		jobs:         jobManager,
		host:         host,
		version:      opts.Version,
	}

	server.grpcServer = grpc.NewServer(
		grpc.Creds(peerCredentials{}),
		grpc.ChainStreamInterceptor(
			logging.StreamLogger(),
			server.authorizeStream,
		),
		grpc.ChainUnaryInterceptor(
			channel.UnaryLifetime(ctx.Done()),
			metrics.UnaryOperation(),
			logging.UnaryLogger(),
			server.authorizeUnary,
			profiling.UnaryProfiler(),
		),
		grpc.MaxSendMsgSize(client.MAX_MSG_SIZE),
	)

	daemongrpc.RegisterDaemonServer(server.grpcServer, server)
	grpc_health_v1.RegisterHealthServer(server.grpcServer, server.healthServer)

	var listener net.Listener

	protocol := strings.ToLower(opts.Protocol)
	address := opts.Address

	switch protocol {
	case "unix":
		if address == "" {
			address = config.DEFAULT_SOCK_ADDR
		}
		perms := os.FileMode(0o600)
		if config.Global.AllowUsers {
			perms = 0o666 // see authorize.go for what they may do
		}
		listener, err = listenUnix(address, perms)
	case "vsock":
		if address == "" {
			return nil, fmt.Errorf("vsock address is required")
		}
		if !strings.Contains(address, ":") {
			return nil, fmt.Errorf("vsock address must be in the format cid:port")
		}
		portStr := strings.Split(address, ":")[1]
		port, parseErr := strconv.ParseUint(portStr, 10, 32)
		if parseErr != nil {
			return nil, fmt.Errorf("failed to parse vsock port: %w", parseErr)
		}
		listener, err = vsock.Listen(uint32(port), nil)
	default:
		err = fmt.Errorf("invalid protocol: %s", protocol)
	}
	if err != nil {
		return nil, err
	}

	server.listener = listener

	log.Ctx(ctx).Info().Str("mac", host.MAC).Str("id", host.ID).Str("hostname", host.Hostname).Msg("host")

	return server, err
}

// Listens on a unix socket, creating its directory if needed. A daemon that was killed
// leaves its socket file behind, which would fail the bind, so it is removed first,
// unless another daemon is still serving on it.
func listenUnix(address string, perms os.FileMode) (net.Listener, error) {
	err := os.MkdirAll(filepath.Dir(address), 0o755)
	if err != nil {
		return nil, fmt.Errorf("failed to create socket directory: %w", err)
	}

	// Serialize concurrent starts on the same address, so only one of them can find the socket stale
	lock, err := os.OpenFile(address+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("failed to open socket lock: %w", err)
	}
	defer lock.Close() // releases the lock
	err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
	if err != nil {
		return nil, fmt.Errorf("failed to lock socket: %w", err)
	}

	if conn, err := net.Dial("unix", address); err == nil {
		conn.Close()
		return nil, fmt.Errorf("another daemon is already listening on %s", address)
	}
	info, err := os.Lstat(address)
	if err == nil {
		if info.Mode().Type() != os.ModeSocket {
			return nil, fmt.Errorf("%s exists and is not a socket", address)
		}
		err = os.Remove(address)
		if err != nil {
			return nil, fmt.Errorf("failed to remove stale socket: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	listener, err := net.Listen("unix", address)
	if err != nil {
		return nil, err
	}
	err = os.Chmod(address, perms)
	if err != nil {
		listener.Close()
		return nil, err
	}

	return listener, nil
}

// Takes in a context that allows for cancellation from the cmdline
func (s *Server) Launch(ctx context.Context) (err error) {
	lifetime, cancel := context.WithCancel(ctx)
	s.lifetime = lifetime
	s.cancel = cancel

	go func() {
		err := s.grpcServer.Serve(s.listener)
		if err != nil {
			cancel()
		}
		s.healthServer.Shutdown()
	}()

	s.healthServer.Resume()
	log.Ctx(ctx).Info().Str("address", s.listener.Addr().String()).Msg("server listening")

	<-lifetime.Done()
	err = lifetime.Err()

	s.Stop()

	return
}

func (s *Server) Stop() {
	s.grpcServer.GracefulStop()
	s.listener.Close()
	s.wg.Wait()
	log.Info().Msg("stopped server gracefully")
}

func (s *Server) ReloadPlugins(ctx context.Context, req *daemon.Empty) (*daemon.Empty, error) {
	plugins.Load()

	return &daemon.Empty{}, nil
}

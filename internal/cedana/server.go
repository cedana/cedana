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
	"github.com/cedana/cedana/pkg/utils"
	"github.com/cedana/cedana/pkg/version"
	"github.com/mdlayher/vsock"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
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

	var database db.DB
	database, err = db.NewSqliteDB(ctx, config.Global.DB.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to create local sqlite db: %w", err)
	}

	if config.Global.DB.Remote {
		database = db.NewPropagatorDB(ctx, config.Global.Connection, database)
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

	jobManager, err := job.NewManagerLazy(ctx, wg, host, pluginManager, gpuManager, database)
	if err != nil {
		return nil, fmt.Errorf("failed to create job manager: %w", err)
	}

	callers, socketGID, err := newAccess(config.Global.SocketGroup)
	if err != nil {
		return nil, err
	}

	server = &Server{
		Cedana: Cedana{
			gpus:     gpuManager,
			plugins:  pluginManager,
			wg:       wg,
			lifetime: ctx,
		},
		grpcServer: grpc.NewServer(
			grpc.Creds(peerCredentials{}),
			grpc.ChainStreamInterceptor(
				callers.stream(),
				logging.StreamLogger(),
			),
			grpc.ChainUnaryInterceptor(
				callers.unary(),
				channel.UnaryLifetime(ctx.Done()),
				logging.UnaryLogger(),
				profiling.UnaryProfiler(),
			),
			grpc.MaxSendMsgSize(client.MAX_MSG_SIZE),
		),
		healthServer: health.NewServer(),
		db:           database,
		jobs:         jobManager,
		host:         host,
		version:      opts.Version,
	}

	daemongrpc.RegisterDaemonServer(server.grpcServer, server)
	grpc_health_v1.RegisterHealthServer(server.grpcServer, server.healthServer)
	if config.Global.Reflection {
		reflection.Register(server.grpcServer)
	}

	var listener net.Listener

	protocol := strings.ToLower(opts.Protocol)
	address := opts.Address

	switch protocol {
	case "tcp":
		// Every RPC acts as root, and a caller on TCP cannot be identified as one on the unix
		// socket is, so anyone who could reach the port would be root on this host
		return nil, fmt.Errorf("the daemon does not serve TCP, where it cannot tell who is calling: use unix (or vsock, for a VM's guest)")
	case "unix":
		if address == "" {
			address = config.DEFAULT_SOCK_ADDR
		}
		listener, err = listenUnix(address, socketGID)
	case "vsock":
		if address == "" {
			return nil, fmt.Errorf("vsock address is required")
		}
		if !strings.Contains(address, ":") {
			return nil, fmt.Errorf("vsock address must be in the format cid:port")
		}
		portStr := strings.Split(address, ":")[1]
		port, err := strconv.Atoi(portStr)
		if err != nil {
			return nil, fmt.Errorf("failed to parse vsock port: %w", err)
		}
		listener, err = vsock.Listen(uint32(port), nil)
	default:
		err = fmt.Errorf("invalid protocol: %s", protocol)
	}
	if err != nil {
		return nil, err
	}

	server.listener = listener

	log.Info().Str("mac", host.MAC).Str("id", host.ID).Str("hostname", host.Hostname).Msg("host")

	return server, err
}

// Listens on a unix socket, creating its directory if needed. A daemon that was killed
// leaves its socket file behind, which would fail the bind, so it is removed first,
// unless another daemon is still serving on it.
//
// The socket is root's alone, or also its group's when gid is not 0.
func listenUnix(address string, gid int) (net.Listener, error) {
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
	mode := os.FileMode(config.DEFAULT_SOCK_PERMS)
	if gid != 0 {
		mode = config.DEFAULT_SOCK_GROUP_PERMS
		err = os.Chown(address, -1, gid)
	}
	if err == nil {
		err = os.Chmod(address, mode)
	}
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
	log.Info().Str("address", s.listener.Addr().String()).Msg("server listening")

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

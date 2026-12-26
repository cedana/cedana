package network

import (
	"context"
	"syscall"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
)

// Detect and sets network options for CRIU
// XXX YA: Enforces unsuitable options for CRIU. Some times, we may
// not want to use TCP established connections. Also, for external unix
// sockets, the flag is deprecated. The correct way is to use the
// --external flag in CRIU.
func DetectNetworkOptionsForDump(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		var hasTCP, hasExtUnixSocket bool

		if state := resp.GetState(); state != nil {
			utils.WalkTree(state, "OpenConnections", "Children", func(c *daemon.Connection) bool {
				if c.Type == syscall.SOCK_STREAM { // TCP
					hasTCP = true
				}
				if c.Type == syscall.AF_UNIX { // Interprocess
					hasExtUnixSocket = true
				}
				return true
			})

			var activeTCP bool

			utils.WalkTree(state, "PID", "Children", func(pid uint32) bool {
				var err error
				activeTCP, err = utils.HasActiveTCPConnections(pid)
				if err != nil {
					log.Ctx(ctx).Warn().Err(err).Msgf("Failed to check active TCP connections for PID %d", pid)
				}
				return !activeTCP
			})

			hasTCP = hasTCP || activeTCP
		} else {
			log.Ctx(ctx).Warn().Msg("No process info found. it should have been filled by an adapter")
		}

		if req.GetCriu() == nil {
			req.Criu = &criu_proto.CriuOpts{}
		}

		if hasTCP && !utils.IsRootUser() {
			// Only root can hold open connections still, and take them on again in a restore
			log.Ctx(ctx).Warn().Msg("open TCP connections, if there are any, are closed after a restore: only root can keep them")
			req.Criu.TcpClose = proto.Bool(true)
		}
		req.Criu.TcpEstablished = proto.Bool(hasTCP && !req.GetCriu().GetTcpClose() || req.GetCriu().GetTcpEstablished())
		req.Criu.ExtUnixSk = proto.Bool(hasExtUnixSocket || req.GetCriu().GetExtUnixSk())

		return next(ctx, opts, resp, req)
	}
}

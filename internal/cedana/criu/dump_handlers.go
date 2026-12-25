package criu

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"syscall"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/channel"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/user"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	CRIU_DUMP_LOG_FILE = "criu-dump.log"
)

// ownedBy fails a dump that a user asked for unless all of what it takes is that user's. It looks once the
// processes are stopped, as they could start one with more rights until then. The checkpoint is root's
// until then too.
func ownedBy(caller *syscall.Credential, pid uint32) *criu.NotifyCallback {
	looked := false
	return &criu.NotifyCallback{
		QueryExtFilesFunc: func(context.Context) ([]string, error) {
			looked = true
			return nil, user.OwnsTree(caller, pid)
		},
		PostDumpFunc: func(context.Context, *criu_proto.CriuOpts) error {
			if !looked {
				return errors.New("only root can use this CRIU, which does not say when it stopped the processes")
			}
			return nil
		},
	}
}

// Returns a CRIU dump handler for the server
func Dump(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
	if req.GetCriu() == nil {
		return nil, status.Error(codes.InvalidArgument, "criu options is nil")
	}

	version, err := opts.CRIU.GetCriuVersion(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get CRIU version: %v", err)
	}

	log := log.Ctx(ctx).With().Str("plugin", "CRIU").Int("version", version).Str("operation", "dump").Uint32("PID", resp.State.PID).Logger()

	criuOpts := req.GetCriu()

	// Set CRIU server
	criuOpts.LogFile = proto.String(CRIU_DUMP_LOG_FILE)
	criuOpts.LogLevel = proto.Int32(config.Global.CRIU.LogLevel)
	criuOpts.LogToStderr = proto.Bool(false)
	criuOpts.GhostLimit = proto.Uint64(math.MaxUint64)
	criuOpts.Pid = proto.Int32(int32(resp.GetState().GetPID()))

	uids := resp.GetState().GetUIDs()
	gids := resp.GetState().GetGIDs()
	if len(uids) == 0 || len(gids) == 0 {
		return nil, status.Error(codes.Internal, "missing UIDs/GIDs in process state")
	}
	if caller := user.Caller(ctx); caller != nil {
		opts.CRIUCallback.Include(ownedBy(caller, resp.GetState().GetPID()))
	} else if err = utils.ChownAll(criuOpts.GetImagesDir(), int(uids[0]), int(gids[0])); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to change ownership of dump directory: %v", err)
	}

	log.Info().Msg("CRIU dump starting")
	log.Debug().Interface("opts", criuOpts).Msg("CRIU dump options")

	ctx, end := profiling.StartTimingCategory(ctx, "criu", opts.CRIU.Dump)

	_, err = opts.CRIU.Dump(ctx, criuOpts, opts.CRIUCallback)

	end()

	logFromFile(log, filepath.Join(criuOpts.GetImagesDir(), CRIU_DUMP_LOG_FILE))

	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed CRIU dump: %v", err)
	}

	// A signed checkpoint was given to root when it was signed, and stays root's
	if config.Global.Checkpoint.SigningKey == "" {
		utils.ChownAll(criuOpts.GetImagesDir(), int(uids[0]), int(gids[0]))
	}

	return channel.Broadcaster(utils.WaitForPidCtx(opts.Lifetime, resp.State.PID)), nil
}

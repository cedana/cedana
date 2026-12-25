package cedana

// What a user of the machine who isn't root may ask the daemon, which itself is root: to run, checkpoint
// and restore processes of their own, with no more rights than they have. Everything else is refused.

import (
	"context"
	"strings"
	"syscall"

	"buf.build/gen/go/cedana/cedana/grpc/go/daemon/daemongrpc"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/internal/cedana/job"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/user"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// userMay has the calls that users may make, each with its check of the request, which it also limits to
// what the user may ask. List and Attach check what they give themselves.
var userMay = map[string]func(*Server, context.Context, *syscall.Credential, any) error{
	grpc_health_v1.Health_Check_FullMethodName: nil,
	daemongrpc.Daemon_List_FullMethodName:      nil,
	daemongrpc.Daemon_Attach_FullMethodName:    nil,

	daemongrpc.Daemon_Run_FullMethodName: func(s *Server, _ context.Context, u *syscall.Credential, req any) error {
		return userRun(u, req.(*daemon.RunReq))
	},
	daemongrpc.Daemon_Manage_FullMethodName: func(s *Server, _ context.Context, u *syscall.Credential, req any) error {
		r := req.(*daemon.RunReq)
		r.UID = u.Uid
		if err := userRun(u, r); err != nil {
			return err
		}
		if err := user.OwnsTree(u, r.GetDetails().GetProcess().GetPID()); err != nil {
			return status.Error(codes.PermissionDenied, err.Error())
		}
		return nil
	},
	daemongrpc.Daemon_Dump_FullMethodName: func(s *Server, ctx context.Context, u *syscall.Credential, req any) error {
		r := req.(*daemon.DumpReq)
		if err := s.userWorkload(ctx, u, r.GetType(), r.GetDetails()); err != nil {
			return err
		}
		switch {
		case r.Dir != "" || r.Name != "":
			return onlyRoot("choose where a checkpoint goes")
		case strings.Contains(config.Global.Checkpoint.Dir, "://"):
			return onlyRoot("use %s, where this machine keeps checkpoints", config.Global.Checkpoint.Dir)
		}
		r.Details = userDetails(r.GetDetails())
		var err error
		r.Criu, err = userCriuOpts(r.Criu)
		return err
	},
	daemongrpc.Daemon_Restore_FullMethodName: func(s *Server, ctx context.Context, u *syscall.Credential, req any) error {
		r := req.(*daemon.RestoreReq)
		if err := s.userWorkload(ctx, u, r.GetType(), r.GetDetails()); err != nil {
			return err
		}
		r.UID, r.GID, r.Groups = u.Uid, u.Gid, u.Groups
		r.Details, r.GPUID = userDetails(r.GetDetails()), ""
		var err error
		r.Criu, err = userCriuOpts(r.Criu)
		return err
	},

	daemongrpc.Daemon_Get_FullMethodName: func(s *Server, ctx context.Context, u *syscall.Credential, req any) error {
		return s.ownJobs(ctx, u, req.(*daemon.GetReq).GetJID())
	},
	daemongrpc.Daemon_Kill_FullMethodName: func(s *Server, ctx context.Context, u *syscall.Credential, req any) error {
		return s.ownJobs(ctx, u, req.(*daemon.KillReq).GetJIDs()...)
	},
	daemongrpc.Daemon_Delete_FullMethodName: func(s *Server, ctx context.Context, u *syscall.Credential, req any) error {
		return s.ownJobs(ctx, u, req.(*daemon.DeleteReq).GetJIDs()...)
	},
	daemongrpc.Daemon_GetCheckpoint_FullMethodName: func(s *Server, ctx context.Context, u *syscall.Credential, req any) error {
		r := req.(*daemon.GetCheckpointReq)
		if r.ID != nil {
			return s.ownCheckpoint(ctx, u, r.GetID())
		}
		return s.ownJobs(ctx, u, r.GetJID())
	},
	daemongrpc.Daemon_ListCheckpoints_FullMethodName: func(s *Server, ctx context.Context, u *syscall.Credential, req any) error {
		return s.ownJobs(ctx, u, req.(*daemon.ListCheckpointsReq).GetJID())
	},
	daemongrpc.Daemon_DeleteCheckpoint_FullMethodName: func(s *Server, ctx context.Context, u *syscall.Credential, req any) error {
		return s.ownCheckpoint(ctx, u, req.(*daemon.DeleteCheckpointReq).GetID())
	},
}

func (s *Server) authorizeUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if u := callerOf(ctx); u != nil {
		check, ok := userMay[info.FullMethod]
		if !ok {
			return nil, onlyRoot("do this")
		}
		if check != nil {
			if err := check(s, ctx, u, req); err != nil {
				return nil, err
			}
		}
		ctx = user.WithCaller(ctx, u)
	}
	return handler(ctx, req)
}

func (s *Server) authorizeStream(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if _, ok := userMay[info.FullMethod]; !ok && callerOf(stream.Context()) != nil {
		return onlyRoot("do this")
	}
	return handler(srv, stream)
}

func onlyRoot(what string, args ...any) error {
	return status.Errorf(codes.PermissionDenied, "only root can "+what+": use sudo", args...)
}

// userRun limits a run to a process that has the user's rights
func userRun(u *syscall.Credential, r *daemon.RunReq) error {
	if r.Type != "process" {
		return onlyRoot("run or manage a %s", r.Type)
	}
	if r.GPUEnabled || r.GPUTracing || r.GPUID != "" {
		return onlyRoot("run a process with GPU support")
	}
	if r.UID != u.Uid {
		return onlyRoot("run a process as another user")
	}
	r.GID, r.Groups = u.Gid, u.Groups
	return nil
}

// userWorkload refuses the checkpoint or restore of anything but a process, or a job that is one of the
// user's own
func (s *Server) userWorkload(ctx context.Context, u *syscall.Credential, kind string, details *daemon.Details) error {
	if jid := details.GetJID(); jid != "" {
		return s.ownJobs(ctx, u, jid)
	}
	if kind != "process" {
		return onlyRoot("checkpoint or restore a %s", kind)
	}
	return nil
}

// userDetails are only which job or process the request is about: a job's own details say the rest, and
// those of the request would go before them
func userDetails(asked *daemon.Details) *daemon.Details {
	if asked.GetJID() != "" {
		return &daemon.Details{JID: asked.JID}
	}
	return &daemon.Details{Process: &daemon.Process{PID: asked.GetProcess().GetPID()}}
}

// userCriuOpts are the options of CRIU that a user may set, of those asked for. Others name files, or
// make CRIU trust what it otherwise checks.
func userCriuOpts(asked *criu_proto.CriuOpts) (*criu_proto.CriuOpts, error) {
	if asked == nil {
		asked = &criu_proto.CriuOpts{}
	}
	if !asked.GetLinkRemap() {
		asked.LinkRemap = nil
	}
	if len(asked.External) == 0 {
		asked.External = nil
	}
	allowed := &criu_proto.CriuOpts{
		LeaveRunning:    asked.LeaveRunning,
		LeaveStopped:    asked.LeaveStopped,
		TcpEstablished:  asked.TcpEstablished,
		TcpClose:        asked.TcpClose,
		TcpSkipInFlight: asked.TcpSkipInFlight,
		FileLocks:       asked.FileLocks,
		ShellJob:        asked.ShellJob,
	}
	if !proto.Equal(asked, allowed) {
		return nil, onlyRoot("set these options of CRIU")
	}
	return allowed, nil
}

// owns reports whether the job is a process of the user's
func owns(u *syscall.Credential, j *job.Job) bool {
	uid, ok := j.Owner()
	return ok && uid == u.Uid && j.GetType() == "process"
}

// ownJobs refuses jobs that aren't the user's as if there were none
func (s *Server) ownJobs(ctx context.Context, u *syscall.Credential, jids ...string) error {
	if len(jids) == 0 {
		return status.Error(codes.InvalidArgument, "missing JID")
	}
	for _, jid := range jids {
		if j := s.jobs.Get(ctx, jid); j == nil || !owns(u, j) {
			return status.Errorf(codes.NotFound, "job %s not found", jid)
		}
	}
	return nil
}

func (s *Server) ownCheckpoint(ctx context.Context, u *syscall.Credential, id string) error {
	checkpoint := s.jobs.GetCheckpoint(id)
	if checkpoint == nil || s.ownJobs(ctx, u, checkpoint.GetJID()) != nil {
		return status.Error(codes.NotFound, "checkpoint not found")
	}
	return nil
}

package cedana

// Restores with a user's rights.
//
// SECURITY: a restore opens files by the names they had, and gives processes the rights they had. Done by
// root for a user, who can change what those names lead to and what the checkpoint says, it would give
// that user any file and any rights. So it is done by a process that has only the user's, and the one
// capability that CRIU needs for it.

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	osuser "os/user"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/internal/cedana/process"
	"github.com/cedana/cedana/pkg/channel"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/flags"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/user"
	"github.com/cedana/cedana/pkg/utils"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// restoreAsOwner restores a process with the rights of the user who asks for it or, when root does, of
// the user whose checkpoint it is.
func restoreAsOwner(next types.Restore) types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		as := user.Caller(ctx)
		if strings.Contains(req.Path, "://") {
			if as != nil {
				return nil, onlyRoot("restore from %s", req.Path)
			}
			return next(ctx, opts, resp, req)
		}
		if as == nil && req.Type == "process" {
			if as, err = ownerOf(req.Path); err != nil {
				return nil, err
			}
		}
		if as == nil {
			return next(ctx, opts, resp, req)
		}
		req.UID, req.GID, req.Groups = as.Uid, as.Gid, as.Groups

		return restoreAs(as).With(
			process.WritePIDFileForRestore,
			process.SetupIO[daemon.RestoreReq, daemon.RestoreResp],
		)(ctx, opts, resp, req)
	}
}

// ownerOf is the user whose checkpoint it is, nil for root
func ownerOf(path string) (*syscall.Credential, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	uid := info.Sys().(*syscall.Stat_t).Uid
	if uid == 0 {
		return nil, nil
	}
	owner, err := osuser.LookupId(strconv.Itoa(int(uid)))
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "%s belongs to a user this machine does not know (UID %d)", path, uid)
	}
	ids, err := owner.GroupIds()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "groups of %s: %v", owner.Username, err)
	}
	as := &syscall.Credential{Uid: uid, Gid: info.Sys().(*syscall.Stat_t).Gid}
	for _, id := range ids {
		gid, err := strconv.ParseUint(id, 10, 32)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "groups of %s: %v", owner.Username, err)
		}
		as.Groups = append(as.Groups, uint32(gid))
	}
	if !slices.Contains(as.Groups, as.Gid) {
		return nil, status.Errorf(codes.FailedPrecondition, "%s belongs to a group its owner is not in (GID %d)", path, as.Gid)
	}
	return as, nil
}

// restoreAs restores with a cedana of its own, which runs as the user until the restored process exits
func restoreAs(as *syscall.Credential) types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		settings, err := config.WithoutCredentials()
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		if req.Criu == nil {
			req.Criu = &criu_proto.CriuOpts{}
		}
		// Taking on open TCP connections needs more rights than a user has: the process finds them closed
		req.Criu.TcpEstablished, req.Criu.TcpClose = nil, proto.Bool(true)
		criuOpts, err := json.Marshal(req.Criu)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}

		// It answers through pipes: what it restored, or why it could not
		var ours, its [2]*os.File
		for i := range ours {
			if ours[i], its[i], err = os.Pipe(); err != nil {
				return nil, status.Error(codes.Internal, err.Error())
			}
			defer ours[i].Close()
			defer its[i].Close()
			if err := its[i].Chown(int(as.Uid), int(as.Gid)); err != nil {
				return nil, status.Error(codes.Internal, err.Error())
			}
		}

		cmd := exec.Command("/proc/self/exe",
			"--"+flags.ConfigFlag.Full, string(settings),
			"restore", "process", "--"+flags.NoServerFlag.Full,
			"--"+flags.PathFlag.Full, req.Path,
			"--"+flags.CriuOptsFlag.Full, string(criuOpts),
			"--"+flags.ResultFileFlag.Full, "/dev/fd/3",
			"--"+flags.ErrorFileFlag.Full, "/dev/fd/4")
		cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"} // nothing of the caller's
		cmd.Dir = "/"
		cmd.Stdin, cmd.Stdout, cmd.Stderr = opts.IO.Stdin, opts.IO.Stdout, opts.IO.Stderr
		cmd.ExtraFiles = its[:]
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Setsid:      true,
			Credential:  as,
			AmbientCaps: []uintptr{unix.CAP_CHECKPOINT_RESTORE},
		}
		if err := cmd.Start(); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to start the restore: %v", err)
		}
		its[0].Close()
		its[1].Close()

		exited := make(chan int, 1)
		opts.WG.Go(func() {
			cmd.Wait()
			exited <- utils.ExitCode(cmd.ProcessState)
			close(exited)
		})

		// Its ends of the pipes close only when it exits, which is right after a failure
		var data json.RawMessage
		if err := json.NewDecoder(ours[0]).Decode(&data); err != nil {
			reason, _ := io.ReadAll(ours[1])
			return nil, status.Errorf(codes.Internal, "failed to restore as UID %d: %s", as.Uid, reason)
		}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, resp); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to read the restore's result: %v", err)
		}
		return channel.Broadcaster(exited), nil
	}
}

package process

import (
	"context"
	"fmt"
	"strings"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"

	"github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/utils"

	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const STATE_FILE = "process_state.json"

// Sets the PID from the request to the process state
// if not already set before.
func SetPIDForDump(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		if resp.GetState() == nil {
			resp.State = &daemon.ProcessState{}
		}

		if resp.GetState().GetPID() == 0 {
			pid := req.GetDetails().GetProcess().GetPID()
			if pid == 0 {
				return nil, status.Errorf(codes.InvalidArgument, "missing PID")
			}
			resp.State.PID = pid
		}

		return next(ctx, opts, resp, req)
	}
}

// Fills process state in the dump response.
func FillProcessStateForDump(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		state := resp.GetState()
		if state == nil {
			return nil, status.Errorf(
				codes.InvalidArgument,
				"missing state. at least PID is required in resp.state",
			)
		}

		if state.PID == 0 {
			return nil, status.Errorf(
				codes.NotFound,
				"missing PID. Ensure an adapter sets this PID in response.",
			)
		}

		err = utils.FillProcessState(ctx, state.PID, state, true)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to fill process state: %v", err)
		}

		return next(ctx, opts, resp, req)
	}
}

// Saves process state in the dump directory.
func SaveProcessStateForDump(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		state := resp.GetState()
		if state == nil {
			return nil, status.Errorf(
				codes.InvalidArgument,
				"missing state. at least PID is required in resp.state",
			)
		}

		if state.PID == 0 {
			return nil, status.Errorf(
				codes.NotFound,
				"missing PID. Ensure an adapter sets this PID in response.",
			)
		}

		// Save the state to a file in the dump
		if err := utils.SaveJSONToFile(state, STATE_FILE, opts.DumpFs); err != nil {
			log.Ctx(ctx).Warn().Err(err).Str("file", STATE_FILE).Msg("failed to save process state")
		}

		return next(ctx, opts, resp, req)
	}
}

// Detect and sets shell job option for CRIU
func DetectShellJobForDump(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		var isShellJob bool
		if state := resp.GetState(); state != nil {
			if state.SID != state.PID {
				isShellJob = true
			}
		} else {
			log.Ctx(ctx).Warn().Msg("No process info found. it should have been filled by an adapter")
		}

		if req.GetCriu() == nil {
			req.Criu = &criu_proto.CriuOpts{}
		}

		req.Criu.ShellJob = proto.Bool(isShellJob)

		return next(ctx, opts, resp, req)
	}
}

// Detects if the process is using IOUring and sets appropriate options for CRIU
// XXX: Currently IO uring C/R is not supported by CRIU, so we return an error.
// ref: https://criu.org/Google_Summer_of_Code_Ideas#IOUring_support
func DetectIOUringForDump(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		state := resp.GetState()
		if state == nil {
			log.Ctx(ctx).Warn().Msg("no process info found. it should have been filled by an adapter")
			return next(ctx, opts, resp, req)
		}

		var ioUring bool

		utils.WalkTree(state, "OpenFiles", "Children", func(f *daemon.File) bool {
			if strings.Contains(f.Path, "io_uring") {
				ioUring = true
			}
			return !ioUring
		})

		if ioUring {
			return nil, status.Errorf(codes.Unimplemented, "IOUring dump is not supported at the moment")
		}

		return next(ctx, opts, resp, req)
	}
}

// Detects any open files that are in an external namespace
// and sets appropriate options for CRIU.
// Also detects any TTY files and sets options for CRIU.
// Keeps the initial pass for older CRIU builds, then refreshes the list from
// CRIU's query-ext-files hook after CRIU has seized the process tree.
func AddExternalFilesForDump(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		state := resp.GetState()
		if state == nil {
			log.Ctx(ctx).Warn().Msg("no process info found. it should have been filled by an adapter")
			return next(ctx, opts, resp, req)
		}

		if req.GetCriu() == nil {
			req.Criu = &criu_proto.CriuOpts{}
		}

		req.Criu.External = append(req.Criu.External, externalFileKeys(state)...)

		// CRIU queries again after seizing the process tree. Re-read the frozen
		// tree so file and mount changes since the initial snapshot are included.
		if opts.CRIUCallback != nil {
			pid := state.PID
			opts.CRIUCallback.Include(&criu.NotifyCallback{
				Name: "external-files",
				QueryExtFilesFunc: func(ctx context.Context) ([]string, error) {
					frozen := &daemon.ProcessState{}
					if err := utils.FillProcessState(ctx, pid, frozen, true); err != nil {
						return nil, err
					}
					return externalFileKeys(frozen), nil
				},
			})
		}

		return next(ctx, opts, resp, req)
	}
}

// externalFileKeys returns the CRIU '--external' keys for every open file in the state tree that lives outside the process's mount table.
func externalFileKeys(state *daemon.ProcessState) []string {
	mounts := make(map[uint64]any)
	utils.WalkTree(state, "Mounts", "Children", func(m *daemon.Mount) bool {
		mounts[m.ID] = nil
		return true
	})

	var keys []string

	utils.WalkTree(state, "OpenFiles", "Children", func(f *daemon.File) bool {
		isPipe := strings.HasPrefix(f.Path, "pipe")
		isSocket := strings.HasPrefix(f.Path, "socket")
		isAnon := strings.HasPrefix(f.Path, "anon_inode")
		isMemfd := strings.HasPrefix(f.Path, "/memfd:")
		_, mountFound := mounts[f.MountID]

		// A file is external if it's from outside the process's mount namespace.
		// Pipes, sockets, memfds and anon_inodes are internal (not real files from external mounts).
		// A file is external only if its mount ID is not in the process's mount table AND it's a real file.
		internal := mountFound || isPipe || isSocket || isAnon || isMemfd
		external := !internal

		if external {
			if f.IsTTY {
				log.Trace().Str("path", f.Path).Uint64("rdev", f.Rdev).Uint64("dev", f.Dev).Msg("marking TTY file as external")
				keys = append(keys, fmt.Sprintf("tty[%x:%x]", f.Rdev, f.Dev))
			} else {
				log.Trace().Str("path", f.Path).Uint64("mount_id", f.MountID).Uint64("inode", f.Inode).Msg("marking file as external")
				keys = append(keys, fmt.Sprintf("file[%x:%x]", f.MountID, f.Inode))
			}
		}

		return true
	})

	return keys
}

func AddExternalMountsForDump(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		req.Criu.External = append(req.Criu.External, fmt.Sprintf("mnt[]:%s", "ms"))
		req.Criu.SetAutoExtMnt(true)
		req.Criu.SetExtMasters(true)
		return next(ctx, opts, resp, req)
	}
}

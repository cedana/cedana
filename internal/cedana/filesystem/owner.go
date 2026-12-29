package filesystem

// Whose a checkpoint is. Root's, unless DumpForUser finds its user.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/user"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/rs/zerolog/log"
)

// DumpForUser has root's dump of a user's processes be that user's, for types whose processes are of users
// of this machine. It fails the dump unless all it takes is that user's to read already. It looks once the
// processes are stopped, as they could start one with more rights until then. (Of a dump by the user, CRIU
// sees to it.)
func DumpForUser(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		if !utils.IsRootUser() {
			return next(ctx, opts, resp, req)
		}
		opts.CRIUCallback.Include(&criu.NotifyCallback{
			Name: "owner",
			QueryExtFilesFunc: func(context.Context) ([]string, error) {
				state := resp.GetState()
				if len(state.GetUIDs()) == 0 || len(state.GetGIDs()) == 0 {
					return nil, errors.New("missing UIDs/GIDs in process state")
				}
				owner := &syscall.Credential{Uid: state.GetUIDs()[0], Gid: state.GetGIDs()[0], Groups: state.GetGroups()}
				if owner.Uid == 0 {
					return nil, nil
				}
				if err := user.OwnsTree(owner, state.GetPID()); err != nil {
					return nil, err
				}
				if strings.Contains(req.Dir, "://") || config.Global.Checkpoint.SigningKey != "" {
					return nil, nil // what is signed, or a storage plugin's, stays root's
				}
				if err := canGive(req.Dir, owner); err != nil {
					return nil, fmt.Errorf("cannot give the checkpoint to its user, which the storage must let root do: %w", err)
				}
				opts.Stored.Owner = owner
				return nil, nil
			},
		})
		return next(ctx, opts, resp, req)
	}
}

// canGive checks that files in the directory can be given to the user: storage that refuses it would be
// found out only after the processes are gone.
func canGive(dir string, owner *syscall.Credential) error {
	file, err := os.CreateTemp(dir, ".owner-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	return errors.Join(file.Chown(int(owner.Uid), int(owner.Gid)), file.Close())
}

// GiveToUser gives what a dump stored in path to its owner, if it has one, once it is complete: until then
// root writes in it, where that user could put a link in the way. For the same reason a directory goes
// after what is in it, and is given as dir, which has it open (nil for a file). The processes may be gone by
// now, so if it fails, that and what is left stays root's.
func GiveToUser(ctx context.Context, path string, dir *os.File, stored *types.Stored, resp *daemon.DumpResp) {
	if stored.Owner == nil {
		return
	}
	from := path
	if dir != nil {
		from = PathOf(dir, path) + "/." // the directory, not the link to it
	}
	var paths []string
	err := filepath.WalkDir(from, func(path string, _ fs.DirEntry, err error) error {
		paths = append(paths, path)
		return err
	})
	for _, path := range slices.Backward(paths) {
		err = errors.Join(err, os.Lchown(path, int(stored.Owner.Uid), int(stored.Owner.Gid)))
	}
	if err != nil {
		stored.Owner = nil
		log.Ctx(ctx).Error().Err(err).Str("path", path).Msg("failed to give the checkpoint to its user")
		resp.Messages = append(resp.Messages, fmt.Sprintf("Only root can restore %s, as it could not be given to its user: %v", path, err))
	}
}

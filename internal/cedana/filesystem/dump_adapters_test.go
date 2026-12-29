package filesystem

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/types"
	"google.golang.org/protobuf/proto"
)

// bucket is remote storage, which has a file once it is closed. Each write fails with broken.
type bucket struct {
	Storage
	files  map[string]string
	broken error
}

type object struct {
	strings.Builder
	b    *bucket
	path string
}

func (b *bucket) IsRemote() bool { return true }

func (b *bucket) Create(_ context.Context, path string) (io.WriteCloser, error) {
	return &object{b: b, path: path}, nil
}

func (b *bucket) Delete(ctx context.Context, path string) error {
	if ctx.Err() == nil {
		delete(b.files, path)
	}
	return ctx.Err()
}

func (o *object) Write(p []byte) (int, error) {
	if o.b.broken != nil {
		return 0, o.b.broken
	}
	return o.Builder.Write(p)
}

func (o *object) Close() error {
	o.b.files[o.path] = o.String()
	return nil
}

// A dump that fails leaves nothing in storage, and its images only where they are all that is left
// of the process.
func TestFailedDump(t *testing.T) {
	broken := errors.New("broken")
	for _, c := range []struct {
		what         string
		dump, write  error
		async, leave bool
		stored, kept bool
	}{
		{what: "dumped", stored: true},
		{what: "dumped, left running", leave: true, stored: true},
		{what: "CRIU fails", dump: broken},
		{what: "CRIU fails, left running", dump: broken, leave: true},
		{what: "storage fails", write: broken},
		{what: "storage fails, left running", write: broken, leave: true},
		{what: "storage fails later", write: broken, async: true, kept: true},
		{what: "storage fails later, left running", write: broken, async: true, leave: true},
	} {
		t.Run(c.what, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			storage := &bucket{files: map[string]string{}, broken: c.write}
			opts := types.Opts{Storage: storage, Stored: &types.Stored{}, WG: &sync.WaitGroup{}, CRIUCallback: &criu_client.NotifyCallbackMulti{}}
			req := &daemon.DumpReq{Name: "c1", Dir: "cedana://", Async: c.async, Criu: &criu_proto.CriuOpts{LeaveRunning: proto.Bool(c.leave)}}
			_, err := DumpFilesystem(func(_ context.Context, opts types.Opts, _ *daemon.DumpResp, req *daemon.DumpReq) (func() <-chan int, error) {
				if err := os.WriteFile(filepath.Join(req.GetCriu().GetImagesDir(), "pages.img"), []byte("memory"), 0o600); err != nil {
					t.Fatal(err)
				}
				if c.write != nil && !c.async {
					defer cancel() // the caller went away
				}
				if c.dump != nil {
					return nil, c.dump
				}
				return nil, opts.CRIUCallback.PostDump(ctx, req.GetCriu())
			})(ctx, opts, &daemon.DumpResp{}, req)
			opts.WG.Wait()
			if failed := c.dump != nil || c.write != nil && !c.async; failed != (err != nil) {
				t.Errorf("failed: %v, want %v", err, failed)
			}
			if c.async {
				if err := <-opts.Stored.Done; !errors.Is(err, broken) {
					t.Errorf("storing it: %v", err)
				}
			}
			if stored := slices.Collect(maps.Keys(storage.files)); (len(stored) > 0) != c.stored {
				t.Errorf("in storage: %v", stored)
			}
			if _, err := os.Stat(filepath.Join(os.TempDir(), "c1", "pages.img")); (err == nil) != c.kept {
				t.Errorf("images kept: %v, want %v", err == nil, c.kept)
			}
		})
	}
}

// Root may be asked for a dump of a user's process in a directory of theirs, where they can put another
// directory in place of the dump's at any time. Root goes on with its own.
func TestDumpIntoAUsersDirectory(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	const user = 65534
	dir, secret := t.TempDir(), filepath.Join(t.TempDir(), "secret")
	if err := errors.Join(os.Chown(dir, user, user), os.WriteFile(secret, []byte("root's"), 0o600)); err != nil {
		t.Fatal(err)
	}
	path, aside := filepath.Join(dir, "dump"), filepath.Join(dir, "aside")
	stored := &types.Stored{Owner: &syscall.Credential{Uid: user, Gid: user}}
	opts := types.Opts{Storage: &Storage{}, Stored: stored, CRIUCallback: &criu_client.NotifyCallbackMulti{}}
	_, err := DumpFilesystem(func(_ context.Context, opts types.Opts, _ *daemon.DumpResp, _ *daemon.DumpReq) (func() <-chan int, error) {
		if err := errors.Join(os.Rename(path, aside), os.Mkdir(path, 0o755), os.Symlink(secret, path+"/state")); err != nil {
			return nil, err
		}
		file, err := opts.DumpFs.Create("state")
		if err != nil {
			return nil, err
		}
		return nil, file.Close()
	})(t.Context(), opts, &daemon.DumpResp{}, &daemon.DumpReq{Dir: dir, Name: "dump", Compression: "none", Criu: &criu_proto.CriuOpts{LeaveRunning: proto.Bool(true)}})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(secret); string(got) != "root's" {
		t.Error("root wrote through the user's link")
	}
	for _, given := range []string{aside, aside + "/state"} {
		info, err := os.Lstat(given)
		if err != nil {
			t.Fatal(err)
		}
		if info.Sys().(*syscall.Stat_t).Uid != user {
			t.Errorf("%s was not given to the user", filepath.Base(given))
		}
	}
}

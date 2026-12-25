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

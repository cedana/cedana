package apptainer

import (
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/spf13/afero"
)

// streamLikeFs models the write rules of the streaming dump filesystem
// (internal/cedana/streamer.Fs): OpenFile is not implemented, and a file is a stream
// that can be created only once.
type streamLikeFs struct {
	afero.Fs
	mu      sync.Mutex
	created map[string]bool
}

func newStreamLikeFs() *streamLikeFs {
	return &streamLikeFs{Fs: afero.NewMemMapFs(), created: map[string]bool{}}
}

func (s *streamLikeFs) Create(name string) (afero.File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.created[name] {
		return nil, fmt.Errorf("%s: stream already created", name)
	}
	s.created[name] = true
	return s.Fs.Create(name)
}

func (s *streamLikeFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	return nil, fmt.Errorf("not implemented for streaming")
}

func TestSaveSpecToDumpOnStreamingFs(t *testing.T) {
	fs := newStreamLikeFs()
	if err := saveSpecToDump(fs, &containerSpec{Version: 1, Subcommand: "exec", ImagePath: "/x.sif"}); err != nil {
		t.Fatalf("saveSpecToDump on a streaming fs: %v", err)
	}
	spec, err := loadSpecFromDump(fs.Fs)
	if err != nil || spec == nil || spec.ImagePath != "/x.sif" {
		t.Fatalf("spec=%+v err=%v", spec, err)
	}
}

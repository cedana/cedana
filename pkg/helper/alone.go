package helper

// What a node does while it can't reach the spoke: it keeps what it has to say on its disk, and finds
// checkpoints in storage by itself.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	aboutFile    = "about"
	reportSuffix = ".report"
	// KEPT_REPORTS_FOR is how long a report kept on disk waits for the spoke.
	KEPT_REPORTS_FOR = 7 * 24 * time.Hour
)

// About is what the spoke last told the node of its cluster, nil before it ever did.
func (h *Helper) About() *apiv1.About {
	h.mu.Lock()
	about := h.about
	h.mu.Unlock()
	if about != nil {
		return about
	}
	data, err := os.ReadFile(filepath.Join(h.State, aboutFile))
	about = &apiv1.About{}
	if h.State == "" || err != nil || proto.Unmarshal(data, about) != nil {
		return nil
	}
	return about
}

func (h *Helper) keepAbout(about *apiv1.About) {
	h.mu.Lock()
	h.about = about
	h.mu.Unlock()
	if h.State == "" {
		return
	}
	if err := h.keep(aboutFile, about); err != nil {
		log.Error().Err(err).Msg("what the spoke told of the cluster could not be kept: this node can't go on without it")
	}
}

// keep writes a message in the node's state, whole or not at all.
func (h *Helper) keep(name string, msg proto.Message) error {
	data, err := proto.Marshal(msg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(h.State, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(h.State, "."+name)
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(h.State, name))
}

// keepReport keeps a report on disk, so that it outlives this process, and returns what forgets it.
func (h *Helper) keepReport(msg *apiv1.NodeMessage) (forget func()) {
	if h.State == "" {
		return nil
	}
	name := fmt.Sprintf("%020d%s", time.Now().UnixNano(), reportSuffix) // sorts by age
	if err := h.keep(name, msg); err != nil {
		log.Error().Err(err).Msg("a report could not be kept on disk: it is lost if this helper stops before the spoke has it")
		return nil
	}
	return func() { os.Remove(filepath.Join(h.State, name)) }
}

// LoadReports takes up the reports that a helper before this one could not deliver. Call it before
// Supervise.
func (h *Helper) LoadReports() {
	files, _ := filepath.Glob(filepath.Join(h.State, "*"+reportSuffix))
	slices.Sort(files)
	for _, file := range files {
		info, err := os.Stat(file)
		if err != nil {
			continue
		}
		data, err := os.ReadFile(file)
		msg := &apiv1.NodeMessage{}
		until := info.ModTime().Add(KEPT_REPORTS_FOR)
		if err != nil || proto.Unmarshal(data, msg) != nil || time.Now().After(until) {
			log.Warn().Str("file", file).Msg("a report could not be read, or is too old; removed")
			os.Remove(file)
			continue
		}
		h.deliver(msg, until, func() { os.Remove(file) })
	}
}

// Checkpoint does work that this node gives itself, as it does the spoke's, and reports it. op says all
// there is to know of the operation, as the spoke has not heard of it.
func (h *Helper) Checkpoint(ctx context.Context, op *apiv1.Operation, work *apiv1.CheckpointWork) {
	h.checkpoint(ctx, op, work)
}

// ErrNone is of a search that read all of a directory and found no checkpoint.
var ErrNone = errors.New("no such checkpoint")

// Newest is the manifest of the newest checkpoint in dir that match takes, found without the spoke, or
// ErrNone. Checkpoints are named by ids that sort by time, so the newest are read first, and only those
// whose manifest's path maybe takes. Deprecated ones don't count.
func (h *Helper) Newest(ctx context.Context, dir string, maybe func(path string) bool, match func(*daemon.Manifest) bool) (*daemon.Manifest, error) {
	list, err := h.Daemon.ListPath(ctx, &daemon.ListPathReq{Path: dir})
	if err != nil {
		return nil, err
	}
	var manifests []string
	for _, entry := range list.GetEntries() {
		if name := entry.GetName(); strings.HasSuffix(name, manifest.Suffix) && maybe(under(dir, name)) {
			manifests = append(manifests, name)
		}
	}
	slices.Sort(manifests)
	slices.Reverse(manifests)
	for page := range slices.Chunk(manifests, SCAN_PARALLELISM) {
		found := make([]*daemon.Manifest, len(page))
		errs := make([]error, len(page))
		var wg sync.WaitGroup
		for i, name := range page {
			wg.Go(func() {
				path := under(dir, name)
				m, err := h.manifest(ctx, path)
				if errors.Is(err, manifest.ErrInvalid) || status.Code(err) == codes.NotFound {
					return
				}
				if errs[i] = err; err != nil {
					return
				}
				m.Path = strings.TrimSuffix(path, manifest.Suffix) // where it is, not where it says
				if m.GetDeprecated() == nil && names(name, idOf(m)) && match(m) {
					found[i] = m
				}
			})
		}
		wg.Wait()
		for i := range page {
			if errs[i] != nil {
				return nil, errs[i] // it may be the one
			}
			if found[i] != nil {
				return found[i], nil
			}
		}
	}
	return nil, ErrNone
}

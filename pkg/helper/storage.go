package helper

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
	"github.com/cedana/cedana/pkg/config"
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// How many manifests are read from storage at a time.
const SCAN_PARALLELISM = 16

// How many checkpoints one answer to a scan carries: a directory's whole list in one message
// could outgrow what the spoke takes.
const SCAN_PAGE = 200

// storage does the work in checkpoint storage and answers: once, or for a scan, a page at a time.
func (h *Helper) storage(ctx context.Context, work *apiv1.StorageWork, send func(*apiv1.NodeMessage) error) {
	answer := func(result *apiv1.StorageResult) error {
		return send(apiv1.NodeMessage_builder{Storage: result}.Build())
	}
	result := apiv1.StorageResult_builder{Id: work.GetId()}.Build()
	var err error
	switch {
	case work.HasScan():
		dir := work.GetScan()
		if dir == "" {
			dir = config.Global.Checkpoint.Dir
		}
		result.SetDirectory(dir)
		err = h.scan(ctx, result, answer)
	case work.HasDelete():
		for _, path := range work.GetDelete().GetPaths() {
			// Gone already is what was asked for.
			if _, e := h.Daemon.DeletePath(ctx, &daemon.DeletePathReq{Path: path}); e != nil && status.Code(e) != codes.NotFound {
				err = errors.Join(err, e)
			}
		}
	case work.HasPrune():
		for _, path := range work.GetPrune().GetPaths() {
			if _, e := h.Daemon.DeletePath(ctx, &daemon.DeletePathReq{Path: path, KeepManifest: true}); e != nil && status.Code(e) != codes.NotFound {
				err = errors.Join(err, e)
			}
		}
	case work.HasCheck():
		// Every task's dump has to restore here.
		for _, path := range work.GetCheck().GetPaths() {
			resp, e := h.Daemon.Compatibility(ctx, &daemon.CompatibilityReq{Path: path})
			if e != nil {
				err = errors.Join(err, e)
				continue
			}
			result.SetBlocks(append(result.GetBlocks(), resp.GetBlocks()...))
			result.SetWarnings(append(result.GetWarnings(), resp.GetWarnings()...))
		}
	case work.HasDeprecate():
		for _, path := range work.GetDeprecate().GetPaths() {
			if _, e := h.Daemon.Deprecate(ctx, &daemon.DeprecateReq{Path: path, By: work.GetDeprecate().GetBy()}); e != nil {
				err = errors.Join(err, e)
			}
		}
	}
	if err != nil {
		result.SetError(err.Error())
		log.Error().Err(err).Str("work_id", work.GetId()).Msg("storage work failed")
	}
	if ctx.Err() == nil {
		if err := answer(result); err != nil {
			log.Warn().Err(err).Str("work_id", result.GetId()).Msg("could not answer the spoke's storage work")
		}
	}
}

// under is the path of name in dir, as a dump there has it: "cedana:///a.tar" in "cedana://", whose
// own slashes stay.
func under(dir, name string) string {
	scheme, rest, remote := strings.Cut(dir, "://")
	if !remote {
		return strings.TrimRight(dir, "/") + "/" + name
	}
	return scheme + "://" + strings.TrimRight(rest, "/") + "/" + name
}

// scan keeps only the current page and checkpoints still missing a task. Manifests
// of one checkpoint need not be adjacent, or finish reading in the same order.
func (h *Helper) scan(ctx context.Context, result *apiv1.StorageResult, answer func(*apiv1.StorageResult) error) error {
	dir := result.GetDirectory()
	list, err := h.Daemon.ListPath(ctx, &daemon.ListPathReq{Path: dir})
	if status.Code(err) == codes.Unimplemented {
		// Still an error too, for a spoke that does not know unlisted: an empty scan would
		// read as every checkpoint there gone.
		result.SetUnlisted(true)
		result.SetError(err.Error())
		return nil
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	pending := map[string]*apiv1.Checkpoint{}
	var page []*apiv1.Checkpoint
	size := 0
	// Leave room for the envelope under the spoke's 64 MiB receive limit, even
	// when a page holds large pod specs.
	add := func(c *apiv1.Checkpoint) {
		finishCheckpoint(c)
		n := proto.Size(c)
		if len(page) > 0 && (len(page) == SCAN_PAGE || size+n > 32<<20) {
			sortCheckpoints(page)
			if err := answer(apiv1.StorageResult_builder{Id: result.GetId(), Directory: dir, Checkpoints: page, More: true}.Build()); err != nil {
				cancel(err)
				return
			}
			page = nil
			size = 0
		}
		page = append(page, c)
		size += n
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, SCAN_PARALLELISM)
	for _, entry := range list.GetEntries() {
		if ctx.Err() != nil {
			break
		}
		if !strings.HasSuffix(entry.GetName(), manifest.Suffix) {
			continue
		}
		path := under(dir, entry.GetName())
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			m, err := h.manifest(ctx, path)
			if err != nil {
				// A failed storage read does not mean the checkpoint disappeared.
				// A malformed manifest, unlike an unavailable one, is not usable.
				if !errors.Is(err, errInvalidManifest) && status.Code(err) != codes.NotFound {
					cancel(err)
					return
				}
				log.Warn().Err(err).Str("path", path).Msg("skipping unreadable manifest")
				return
			}
			// SECURITY: a dump taken without the daemon has its manifest from the user who took it, so where it is
			// decides what it is of: neither another dump nor another checkpoint.
			m.Path = strings.TrimSuffix(path, manifest.Suffix)
			if id := m.GetLabels()[manifest.LabelCheckpoint]; !names(entry.GetName(), id) {
				log.Warn().Str("path", path).Str("checkpoint_id", id).Msg("skipping manifest of another checkpoint")
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if ctx.Err() != nil {
				return
			}
			c := addManifest(pending, h.Node, m)
			executions := c.GetSource().GetWorkload().GetExecutions()
			if m.GetLabels()[manifest.LabelCheckpoint] == "" || (len(executions) == 1 && len(c.GetTasks()) == len(executions[0].GetTasks())) {
				delete(pending, c.GetId())
				add(c)
			}
		})
	}
	wg.Wait()
	for _, c := range pending {
		if ctx.Err() != nil {
			break
		}
		add(c)
	}
	sortCheckpoints(page)
	result.SetCheckpoints(page)
	return context.Cause(ctx)
}

// names reports whether a dump's file is named by the checkpoint it says it is part of, as every
// dump the spoke asks for is: <id>, or <id>-<task> where a workload has several.
func names(file, id string) bool {
	return id == "" || strings.HasPrefix(file, id+".") || strings.HasPrefix(file, id+"-")
}

var errInvalidManifest = errors.New("invalid manifest")

func (h *Helper) manifest(ctx context.Context, path string) (*daemon.Manifest, error) {
	file, err := h.Daemon.ReadPath(ctx, &daemon.ReadPathReq{Path: path})
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	m, err := manifest.Parse(data)
	if err != nil {
		return nil, errors.Join(errInvalidManifest, err)
	}
	return m, nil
}

// checkpointsOf puts the dumps back together into checkpoints: the dumps of one checkpoint share
// its id as a label. A dump nobody labelled is a checkpoint of its own, under its name.
func checkpointsOf(node string, manifests []*daemon.Manifest) (checkpoints []*apiv1.Checkpoint) {
	byID := map[string]*apiv1.Checkpoint{}
	for _, m := range manifests {
		addManifest(byID, node, m)
	}
	for _, c := range byID {
		finishCheckpoint(c)
		checkpoints = append(checkpoints, c)
	}
	return checkpoints
}

func addManifest(byID map[string]*apiv1.Checkpoint, node string, m *daemon.Manifest) *apiv1.Checkpoint {
	labels := m.GetLabels()
	id := labels[manifest.LabelCheckpoint]
	if id == "" {
		id = m.GetName()
	}
	c := byID[id]
	if c == nil {
		name := labels[manifest.LabelCheckpointName]
		if name == "" {
			name = m.GetName()
		}
		c = apiv1.Checkpoint_builder{
			Id: id, Name: name, OperationId: labels[manifest.LabelOperation], Policy: labels[manifest.LabelPolicy],
			State:     apiv1.CheckpointState_CHECKPOINT_STATE_READY,
			CreatedAt: timestamppb.New(time.Unix(m.GetCreatedAt(), 0)),
			Parts:     partsOf(m.GetParts()),
		}.Build()
		if asked := labels[manifest.LabelLabels]; asked != "" {
			var l map[string]string
			if json.Unmarshal([]byte(asked), &l) == nil {
				c.SetLabels(l)
			}
		}
		if source := labels[manifest.LabelWorkload]; source != "" {
			w := &apiv1.Workload{}
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal([]byte(source), w); err == nil {
				s := apiv1.CheckpointSource_builder{ClusterId: w.GetClusterId(), Workload: w, Spec: []byte(labels[manifest.LabelSpec])}.Build()
				if len(w.GetExecutions()) == 1 {
					s.SetExecutionId(w.GetExecutions()[0].GetId())
				}
				c.SetSource(s)
			}
		}
		byID[id] = c
	}
	if at := time.Unix(m.GetCreatedAt(), 0); at.Before(c.GetCreatedAt().AsTime()) {
		c.SetCreatedAt(timestamppb.New(at))
	}
	// One deprecated dump is a deprecated checkpoint: it is all of them or none.
	if d := m.GetDeprecated(); d != nil && c.GetDeprecation() == nil {
		c.SetDeprecation(apiv1.Deprecation_builder{At: timestamppb.New(time.Unix(d.GetAt(), 0)), By: d.GetBy()}.Build())
		if c.GetState() != apiv1.CheckpointState_CHECKPOINT_STATE_DELETED {
			c.SetState(apiv1.CheckpointState_CHECKPOINT_STATE_DEPRECATED)
		}
	}
	// Likewise deleted, and its data takes no room any more.
	size := m.GetSize()
	if m.GetDeletedAt() != 0 {
		c.SetState(apiv1.CheckpointState_CHECKPOINT_STATE_DELETED)
		size = 0
	}
	c.SetSizeBytes(c.GetSizeBytes() + size)
	on := labels[manifest.LabelNode]
	if on == "" {
		on = node
	}
	c.SetTasks(append(c.GetTasks(), apiv1.TaskCheckpoint_builder{
		TaskId: labels[manifest.LabelTask], TaskName: labels[manifest.LabelTaskName], Node: on,
		Path: m.GetPath(), StorageState: stored(tierOf(m.GetStorageTier())), StorageTier: tierOf(m.GetStorageTier()),
		Checksum: manifest.Checksum(m), SizeBytes: size, Gpu: m.GetParts()["gpu"] != nil,
	}.Build()))
	return c
}

func sortCheckpoints(checkpoints []*apiv1.Checkpoint) {
	sort.Slice(checkpoints, func(i, j int) bool { return checkpoints[i].GetId() < checkpoints[j].GetId() })
}

func finishCheckpoint(c *apiv1.Checkpoint) {
	tasks := c.GetTasks()
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].GetPath() < tasks[j].GetPath() })
	// A dump that failed, or is still being uploaded, has no manifest. Without every task's,
	// the checkpoint cannot be restored from.
	written := map[string]bool{}
	for _, task := range tasks {
		written[task.GetTaskId()] = true
	}
	for _, exec := range c.GetSource().GetWorkload().GetExecutions() {
		for _, task := range exec.GetTasks() {
			if !written[task.GetId()] {
				c.SetState(apiv1.CheckpointState_CHECKPOINT_STATE_FAILED)
			}
		}
	}
}

// tierOf is a storage's declared tier as the spoke's API has it; unspecified when it declares none.
func tierOf(tier string) apiv1.StorageTier {
	switch tier {
	case cedana_io.TierMemory:
		return apiv1.StorageTier_STORAGE_TIER_MEMORY
	case cedana_io.TierLocalDisk:
		return apiv1.StorageTier_STORAGE_TIER_LOCAL_DISK
	case cedana_io.TierNFS:
		return apiv1.StorageTier_STORAGE_TIER_NFS
	case cedana_io.TierObject:
		return apiv1.StorageTier_STORAGE_TIER_OBJECT
	}
	return apiv1.StorageTier_STORAGE_TIER_UNSPECIFIED
}

// stored is the state of a dump stored on tier: durable on shared storage (NFS and up), and
// otherwise local to the node that wrote it, as is one whose storage declares no tier.
func stored(tier apiv1.StorageTier) apiv1.StorageState {
	switch tier {
	case apiv1.StorageTier_STORAGE_TIER_NFS, apiv1.StorageTier_STORAGE_TIER_OBJECT:
		return apiv1.StorageState_STORAGE_STATE_DURABLE
	}
	return apiv1.StorageState_STORAGE_STATE_LOCAL
}

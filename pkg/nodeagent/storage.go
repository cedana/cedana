package nodeagent

import (
	"context"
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
	"google.golang.org/protobuf/types/known/timestamppb"
)

// How many manifests are read from storage at a time.
const SCAN_PARALLELISM = 16

// How many checkpoints one answer to a scan carries: a directory's whole list in one message
// could outgrow what the spoke takes.
const SCAN_PAGE = 200

// storage does the work in checkpoint storage and answers: once, or for a scan, a page at a time.
func (a *Agent) storage(ctx context.Context, work *apiv1.StorageWork) {
	result := apiv1.StorageResult_builder{Id: work.GetId()}.Build()
	var err error
	switch {
	case work.HasScan():
		dir := work.GetScan()
		if dir == "" {
			dir = config.Global.Checkpoint.Dir
		}
		result.SetDirectory(dir)
		var manifests []*daemon.Manifest
		manifests, err = a.manifests(ctx, dir)
		checkpoints := checkpointsOf(a.Node, manifests)
		for len(checkpoints) > SCAN_PAGE {
			page := apiv1.StorageResult_builder{Id: work.GetId(), Directory: dir, Checkpoints: checkpoints[:SCAN_PAGE], More: true}.Build()
			if !a.answer(page) {
				return
			}
			checkpoints = checkpoints[SCAN_PAGE:]
		}
		result.SetCheckpoints(checkpoints)
	case work.HasDelete():
		for _, path := range work.GetDelete().GetPaths() {
			// Gone already is what was asked for.
			if _, e := a.Daemon.DeletePath(ctx, &daemon.DeletePathReq{Path: path}); e != nil && status.Code(e) != codes.NotFound {
				err = errors.Join(err, e)
			}
		}
	case work.HasCheck():
		// Every task's dump has to restore here.
		for _, path := range work.GetCheck().GetPaths() {
			resp, e := a.Daemon.Compatibility(ctx, &daemon.CompatibilityReq{Path: path})
			if e != nil {
				err = errors.Join(err, e)
				continue
			}
			result.SetBlocks(append(result.GetBlocks(), resp.GetBlocks()...))
			result.SetWarnings(append(result.GetWarnings(), resp.GetWarnings()...))
		}
	case work.HasDeprecate():
		for _, path := range work.GetDeprecate().GetPaths() {
			if _, e := a.Daemon.Deprecate(ctx, &daemon.DeprecateReq{Path: path, By: work.GetDeprecate().GetBy()}); e != nil {
				err = errors.Join(err, e)
			}
		}
	}
	if err != nil {
		result.SetError(err.Error())
		log.Error().Err(err).Str("work_id", work.GetId()).Msg("storage work failed")
	}
	a.answer(result)
}

// answer sends the spoke an answer to its storage work, on the stream held now: the spoke asked on
// that stream and waits only so long, so an answer is not kept for the next. It reports whether it
// was sent.
func (a *Agent) answer(result *apiv1.StorageResult) bool {
	if err := a.sendNow(apiv1.NodeMessage_builder{Storage: result}.Build()); err != nil {
		log.Warn().Err(err).Str("work_id", result.GetId()).Msg("could not answer the spoke's storage work")
		return false
	}
	return true
}

// manifests reads every manifest in dir. One that cannot be read is skipped: its dump is as good
// as incomplete, and it must not hide the others.
func (a *Agent) manifests(ctx context.Context, dir string) (manifests []*daemon.Manifest, err error) {
	list, err := a.Daemon.ListPath(ctx, &daemon.ListPathReq{Path: dir})
	if err != nil {
		return nil, err
	}
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		slots = make(chan struct{}, SCAN_PARALLELISM)
	)
	for _, entry := range list.GetEntries() {
		if !strings.HasSuffix(entry.GetName(), manifest.Suffix) {
			continue
		}
		path := strings.TrimRight(dir, "/") + "/" + entry.GetName() // not filepath.Join, which eats a slash of "://"
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			m, err := a.manifest(ctx, path)
			if err != nil {
				log.Warn().Err(err).Str("path", path).Msg("skipping unreadable manifest")
				return
			}
			mu.Lock()
			manifests = append(manifests, m)
			mu.Unlock()
		})
	}
	wg.Wait()
	return manifests, ctx.Err()
}

func (a *Agent) manifest(ctx context.Context, path string) (*daemon.Manifest, error) {
	file, err := a.Daemon.ReadPath(ctx, &daemon.ReadPathReq{Path: path})
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	return manifest.Parse(data)
}

// checkpointsOf puts the dumps back together into checkpoints: the dumps of one checkpoint share
// its id as a label. A dump nobody labelled is a checkpoint of its own, under its name.
func checkpointsOf(node string, manifests []*daemon.Manifest) (checkpoints []*apiv1.Checkpoint) {
	byID := map[string]*apiv1.Checkpoint{}
	for _, m := range manifests {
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
			checkpoints = append(checkpoints, c)
		}
		if at := time.Unix(m.GetCreatedAt(), 0); at.Before(c.GetCreatedAt().AsTime()) {
			c.SetCreatedAt(timestamppb.New(at))
		}
		// One deprecated dump is a deprecated checkpoint: it is all of them or none.
		if d := m.GetDeprecated(); d != nil && c.GetDeprecation() == nil {
			c.SetDeprecation(apiv1.Deprecation_builder{At: timestamppb.New(time.Unix(d.GetAt(), 0)), By: d.GetBy()}.Build())
			c.SetState(apiv1.CheckpointState_CHECKPOINT_STATE_DEPRECATED)
		}
		c.SetSizeBytes(c.GetSizeBytes() + m.GetSize())
		on := labels[manifest.LabelNode]
		if on == "" {
			on = node
		}
		c.SetTasks(append(c.GetTasks(), apiv1.TaskCheckpoint_builder{
			TaskId: labels[manifest.LabelTask], TaskName: labels[manifest.LabelTaskName], Node: on,
			Path: m.GetPath(), StorageState: stored(tierOf(m.GetStorageTier())), StorageTier: tierOf(m.GetStorageTier()),
			Checksum: manifest.GPUChecksum(m), SizeBytes: m.GetSize(), Gpu: m.GetParts()[manifest.PartGPU] != nil,
		}.Build()))
	}
	sort.Slice(checkpoints, func(i, j int) bool { return checkpoints[i].GetId() < checkpoints[j].GetId() })
	for _, c := range checkpoints {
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
	return checkpoints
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

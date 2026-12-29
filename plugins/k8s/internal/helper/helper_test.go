package helper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/containerd"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/k8s"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/runc"
	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
	"buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/helper"
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/restorereport"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// A node with one pod, team/web-1 (uid-1), of containers "main" and "sidecar".
type fakeDaemon struct {
	forged    bool // its dumps say they are of something else
	failDump  string
	uploading string    // the container whose dump is still being stored after the dump answers
	files     *sync.Map // what is in storage, by path
}

func (d fakeDaemon) ListPath(_ context.Context, req *daemon.ListPathReq, _ ...grpc.CallOption) (*daemon.ListPathResp, error) {
	resp := &daemon.ListPathResp{}
	d.files.Range(func(path, _ any) bool {
		if name, ok := strings.CutPrefix(path.(string), req.GetPath()+"/"); ok {
			resp.Entries = append(resp.Entries, &daemon.PathEntry{Name: name})
		}
		return true
	})
	return resp, nil
}

func (d fakeDaemon) ReadPath(_ context.Context, req *daemon.ReadPathReq, _ ...grpc.CallOption) (io.ReadCloser, error) {
	data, ok := d.files.Load(req.GetPath())
	if !ok {
		return nil, status.Error(codes.NotFound, req.GetPath())
	}
	return io.NopCloser(bytes.NewReader(data.([]byte))), nil
}

func (d fakeDaemon) DeletePath(_ context.Context, req *daemon.DeletePathReq, _ ...grpc.CallOption) (*daemon.DeletePathResp, error) {
	if _, ok := d.files.LoadAndDelete(req.GetPath()); !ok {
		return nil, status.Error(codes.NotFound, req.GetPath())
	}
	d.files.Delete(manifest.Path(req.GetPath()))
	return &daemon.DeletePathResp{}, nil
}

func (d fakeDaemon) Compatibility(_ context.Context, req *daemon.CompatibilityReq, _ ...grpc.CallOption) (*daemon.CompatibilityResp, error) {
	if _, ok := d.files.Load(manifest.Path(req.GetPath())); !ok {
		return nil, status.Error(codes.NotFound, req.GetPath())
	}
	return &daemon.CompatibilityResp{Warnings: []string{"kernel.release: older here"}}, nil
}

func (d fakeDaemon) Deprecate(_ context.Context, req *daemon.DeprecateReq, _ ...grpc.CallOption) (*daemon.DeprecateResp, error) {
	data, ok := d.files.Load(manifest.Path(req.GetPath()))
	if !ok {
		return nil, status.Error(codes.NotFound, req.GetPath())
	}
	m, _ := manifest.Decode(bytes.NewReader(data.([]byte)))
	m.Deprecated = &daemon.Deprecation{At: 1, By: req.GetBy()}
	data, _ = protojson.Marshal(m)
	d.files.Store(manifest.Path(req.GetPath()), data)
	return &daemon.DeprecateResp{}, nil
}

func (fakeDaemon) HealthCheck(context.Context, *daemon.HealthCheckReq, ...grpc.CallOption) (*daemon.HealthCheckResp, error) {
	return &daemon.HealthCheckResp{Parts: map[string]*daemon.Part{"cedana": {Format: 1, Version: "v1"}}}, nil
}

func (fakeDaemon) Query(_ context.Context, req *daemon.QueryReq, _ ...grpc.CallOption) (*daemon.QueryResp, error) {
	if req.GetK8S().GetNames()[0] != "web-1" || req.GetK8S().GetNamespace() != "team" {
		return &daemon.QueryResp{K8S: &k8s.QueryResp{}}, nil
	}
	c := func(name string) *containerd.Containerd {
		return &containerd.Containerd{ID: name, Runc: &runc.Runc{Bundle: name}}
	}
	return &daemon.QueryResp{K8S: &k8s.QueryResp{Pods: []*k8s.Pod{{Name: "web-1", UID: "uid-1", Containerd: []*containerd.Containerd{c("main"), c("sidecar")}}}}}, nil
}

func (d fakeDaemon) Dump(_ context.Context, req *daemon.DumpReq, _ ...grpc.CallOption) (*daemon.DumpResp, *profiling.Data, error) {
	began := time.Now()
	data := &profiling.Data{Name: "dump", Exported: true, Start: began, Steps: []profiling.Step{
		{Name: profiling.STEP_PREPARE, Start: began, Duration: 2e9},
		{Name: "process dump", Start: began.Add(2 * time.Second), Duration: 5e9, IO: 40},
		{Name: "storage write", Start: began.Add(7 * time.Second), Duration: 1e9, IO: 100},
	}}
	if req.GetDetails().GetContainerd().GetID() == d.failDump {
		return nil, data, errors.New("criu failed")
	}
	source := &apiv1.Workload{}
	if err := protojson.Unmarshal([]byte(req.GetLabels()[manifest.LabelWorkload]), source); err != nil || source.GetName() != "web" {
		return nil, data, fmt.Errorf("dump does not say what it is of: %v", req.GetLabels())
	}
	if l := req.GetLabels(); l[manifest.LabelCheckpoint] != "ckpt-1" || l[manifest.LabelOperation] != "op-1" || l[manifest.LabelNode] != "n1" || l[manifest.LabelTaskName] == "" {
		return nil, data, fmt.Errorf("dump does not say which checkpoint it belongs to: %v", l)
	}
	resp := &daemon.DumpResp{
		Paths: []string{req.GetDir() + "/" + req.GetName()}, Checksum: "sha256:abc",
		StorageTier: cedana_io.TierLocalDisk, StorageMetrics: map[string]float64{cedana_io.MetricBytesWritten: 10},
	}
	if strings.Contains(req.GetDir(), "://") {
		resp.StorageTier = cedana_io.TierObject
		resp.StorageMetrics[cedana_io.MetricUploadSeconds] = 2
	}
	d.files.Store(resp.Paths[0], []byte("dump"))
	if req.GetDetails().GetContainerd().GetID() == d.uploading {
		resp.StorageMetrics = nil // known once it is stored
		return resp, data, nil
	}
	if d.forged {
		req.Labels = map[string]string{manifest.LabelCheckpoint: "another", manifest.LabelNode: "n2", manifest.LabelWorkload: `{"name": "theirs"}`}
	}
	m, _ := protojson.Marshal(manifest.New(req, resp, resp.Paths[0], 10, map[string]*daemon.Part{"gpu": manifest.NewPart("", 0, map[string]string{manifest.FactChecksum: resp.Checksum})}, []plugins.Plugin{{Name: "gpu", Type: plugins.EXTERNAL, Version: "v1", Status: plugins.INSTALLED}}))
	d.files.Store(manifest.Path(resp.Paths[0]), m)
	return resp, data, nil
}

func work(pod, uid string, tasks ...string) *apiv1.Work {
	exec := apiv1.Execution_builder{Id: uid, Name: pod}.Build()
	for _, t := range tasks {
		exec.SetTasks(append(exec.GetTasks(), apiv1.Task_builder{Id: uid + "/" + t, Name: t}.Build()))
	}
	return apiv1.Work_builder{
		Operation: apiv1.Operation_builder{Id: "op-1"}.Build(),
		Checkpoint: apiv1.CheckpointWork_builder{
			CheckpointId: "ckpt-1", CheckpointName: "web", CheckpointDir: "s3://bucket", Spec: []byte(`{"kind":"Pod"}`),
			Workload: apiv1.Workload_builder{Namespace: "team", Name: "web", Executions: []*apiv1.Execution{exec}}.Build(),
		}.Build(),
	}.Build()
}

// testHelper is node n1's helper, whose containers are named after their bundles.
func testHelper(d fakeDaemon) *helper.Helper {
	return newHelper(d, "n1", &Pods{Daemon: d, Node: "n1", Container: func(bundle string) (string, *criu.CriuOpts, error) { return bundle, nil, nil }})
}

// run gives the helper work, one piece after the other, and returns what it reported after its hello.
func run(t *testing.T, d fakeDaemon, work ...*apiv1.Work) []*apiv1.NodeMessage {
	t.Helper()
	h := testHelper(d)
	var mu sync.Mutex
	var sent []*apiv1.NodeMessage
	answered := make(chan struct{}, len(work))
	given := 0
	err := h.Serve(context.Background(),
		func(m *apiv1.NodeMessage) error {
			if m.HasHealth() { // comes when the check is done
				return nil
			}
			mu.Lock()
			sent = append(sent, m)
			mu.Unlock()
			if m.HasOperation() || m.HasStorage() {
				answered <- struct{}{}
			}
			return nil
		},
		func() (*apiv1.Work, error) {
			if given > 0 {
				<-answered // the piece before is done
			}
			if given == len(work) {
				return nil, io.EOF
			}
			given++
			return work[given-1], nil
		})
	if err != io.EOF {
		t.Fatal(err)
	}
	if len(sent) == 0 || sent[0].GetHello().GetNode() != "n1" {
		t.Fatalf("the first message should be the hello: %v", sent)
	}
	return sent[1:]
}

// serve gives the helper one checkpoint to write and returns what it reported.
func serve(t *testing.T, d fakeDaemon, w *apiv1.Work) (manifest *apiv1.Checkpoint, end *apiv1.Operation) {
	t.Helper()
	if d.files == nil {
		d.files = &sync.Map{}
	}
	sent := run(t, d, w)
	for _, m := range sent {
		if m.HasCheckpoint() {
			manifest = m.GetCheckpoint()
		}
		if m.HasOperation() {
			end = m.GetOperation()
		}
	}
	if end == nil || end.GetId() != "op-1" {
		t.Fatalf("no end reported for the operation: %v", sent)
	}
	return manifest, end
}

func TestCheckpoint(t *testing.T) {
	manifest, end := serve(t, fakeDaemon{forged: true}, work("web-1", "uid-1", "main", "sidecar"))
	if end.GetState() != apiv1.OperationState_OPERATION_STATE_SUCCEEDED || len(end.GetStages()) != 6 {
		t.Fatalf("end should have three stages for each of the two tasks: %v", end)
	}
	want := []struct {
		name    string
		seconds float64
		bytes   int64
	}{{profiling.STEP_PREPARE, 2, 0}, {"process dump", 5, 40}, {"storage write", 1, 100}}
	ended := time.Time{}
	for i, w := range want {
		s := end.GetStages()[i]
		took := s.GetDuration().AsDuration()
		// The first begins when the helper took the operation up, just before the daemon did
		if s.GetName() != w.name || took.Round(time.Second).Seconds() != w.seconds || s.GetBytes() != w.bytes || s.GetTaskId() == "" {
			t.Errorf("stage %d: %v, want %v", i, s, w)
		}
		if start := s.GetStartedAt().AsTime(); i > 0 && start.Sub(ended).Abs() > time.Millisecond {
			t.Errorf("stage %d starts at %s, not where the one before ends, %s", i, start, ended)
		}
		ended = s.GetStartedAt().AsTime().Add(took)
	}
	if manifest.GetId() != "ckpt-1" || manifest.GetName() != "web" || len(manifest.GetTasks()) != 2 {
		t.Fatalf("manifest: %v", manifest)
	}
	for _, task := range manifest.GetTasks() {
		if task.GetPath() != "s3://bucket/ckpt-1-"+task.GetTaskName() || task.GetNode() != "n1" || task.GetChecksum() != "sha256:abc" || !task.GetGpu() ||
			task.GetStorageState() != apiv1.StorageState_STORAGE_STATE_DURABLE || task.GetStorageTier() != apiv1.StorageTier_STORAGE_TIER_OBJECT {
			t.Errorf("task checkpoint: %v", task)
		}
	}
	if m := end.GetStorageMetrics(); len(m) != 4 || m[0].GetName() != cedana_io.MetricBytesWritten || m[0].GetValue() != 10 || m[0].GetTaskId() == "" || m[1].GetName() != cedana_io.MetricUploadSeconds {
		t.Errorf("end should carry each task's storage metrics: %v", m)
	}
	if manifest.GetOperationId() != "op-1" || manifest.GetSource().GetWorkload().GetName() != "web" || manifest.GetSource().GetExecutionId() != "uid-1" || string(manifest.GetSource().GetSpec()) != `{"kind":"Pod"}` {
		t.Errorf("manifest does not say where it came from: %v", manifest)
	}
	if manifest.GetSizeBytes() != 20 || manifest.GetParts()["cedana"].GetFormat() == 0 {
		t.Errorf("manifest: %v", manifest)
	}
}

// A checkpoint says where each task's dump is: on the node's own disk, in shared storage, or still
// being stored.
func TestCheckpointStorage(t *testing.T) {
	local := work("web-1", "uid-1", "main")
	local.GetCheckpoint().SetCheckpointDir("/var/lib/cedana/checkpoints")
	c, _ := serve(t, fakeDaemon{}, local)
	if task := c.GetTasks()[0]; c.GetState() != apiv1.CheckpointState_CHECKPOINT_STATE_READY ||
		task.GetStorageState() != apiv1.StorageState_STORAGE_STATE_LOCAL || task.GetStorageTier() != apiv1.StorageTier_STORAGE_TIER_LOCAL_DISK {
		t.Errorf("a dump on the node's disk is local: %v", c)
	}

	c, end := serve(t, fakeDaemon{uploading: "sidecar"}, work("web-1", "uid-1", "main", "sidecar"))
	if c.GetState() != apiv1.CheckpointState_CHECKPOINT_STATE_WRITING || len(c.GetTasks()) != 2 || c.GetSource().GetExecutionId() != "uid-1" {
		t.Fatalf("a checkpoint with a dump still being stored is writing: %v", c)
	}
	for _, task := range c.GetTasks() {
		want := apiv1.StorageState_STORAGE_STATE_DURABLE
		if task.GetTaskName() == "sidecar" {
			want = apiv1.StorageState_STORAGE_STATE_WRITING
		}
		if task.GetStorageState() != want || task.GetStorageTier() != apiv1.StorageTier_STORAGE_TIER_OBJECT || task.GetPath() == "" {
			t.Errorf("task %s: %v, want %v", task.GetTaskName(), task, want)
		}
	}
	if len(end.GetStorageMetrics()) != 2 {
		t.Errorf("only the stored dump has metrics yet: %v", end.GetStorageMetrics())
	}

	// One container's dump of two failing fails the checkpoint, and the dump still being stored.
	c, _ = serve(t, fakeDaemon{failDump: "main", uploading: "sidecar"}, work("web-1", "uid-1", "main", "sidecar"))
	if c.GetState() != apiv1.CheckpointState_CHECKPOINT_STATE_FAILED || len(c.GetTasks()) != 1 || c.GetTasks()[0].GetStorageState() != apiv1.StorageState_STORAGE_STATE_FAILED {
		t.Errorf("a failed checkpoint: %v", c)
	}
}

// A stream that breaks does not hold up the next one, and what was in flight reports there.
func TestReportsOnTheNextStream(t *testing.T) {
	h := testHelper(fakeDaemon{files: &sync.Map{}})
	broken, given := errors.New("stream broke"), false
	err := h.Serve(context.Background(),
		func(m *apiv1.NodeMessage) error {
			if m.HasHello() {
				return nil
			}
			return broken
		},
		func() (*apiv1.Work, error) {
			if given {
				return nil, broken
			}
			given = true
			return work("web-1", "uid-1", "main"), nil
		})
	if err != broken {
		t.Fatal(err)
	}
	ended, closed := make(chan *apiv1.Operation, 1), make(chan struct{})
	go h.Serve(context.Background(),
		func(m *apiv1.NodeMessage) error {
			if m.HasOperation() {
				ended <- m.GetOperation()
			}
			return nil
		},
		func() (*apiv1.Work, error) { <-closed; return nil, io.EOF })
	defer close(closed)
	select {
	case op := <-ended:
		if op.GetId() != "op-1" || op.GetState() != apiv1.OperationState_OPERATION_STATE_SUCCEEDED {
			t.Errorf("reported: %v", op)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the checkpoint's end was not reported on the next stream")
	}
}

func TestStorage(t *testing.T) {
	d := fakeDaemon{files: &sync.Map{}}
	serve(t, d, work("web-1", "uid-1", "main", "sidecar"))
	d.files.Store("s3://bucket/broken"+manifest.Suffix, []byte("{"))
	d.files.Store("s3://bucket/lone", []byte("dump"))
	lone, _ := protojson.Marshal(&daemon.Manifest{Name: "lone", Path: "s3://bucket/lone"})
	d.files.Store("s3://bucket/lone"+manifest.Suffix, lone)

	scan := apiv1.Work_builder{Storage: apiv1.StorageWork_builder{Id: "w1", Scan: proto.String("s3://bucket")}.Build()}.Build()
	sent := run(t, d, scan)
	if len(sent) != 1 || sent[0].GetStorage().GetId() != "w1" || sent[0].GetStorage().GetError() != "" || sent[0].GetStorage().GetDirectory() != "s3://bucket" {
		t.Fatalf("scan: %v", sent)
	}
	found := sent[0].GetStorage().GetCheckpoints()
	if len(found) != 2 || found[0].GetId() != "ckpt-1" || len(found[0].GetTasks()) != 2 || found[1].GetId() != "lone" || found[1].GetName() != "lone" {
		t.Fatalf("scan should find the checkpoint of two dumps and the unlabelled dump, and skip the broken manifest: %v", found)
	}

	paths := []string{found[0].GetTasks()[0].GetPath(), found[0].GetTasks()[1].GetPath(), "s3://bucket/gone"}
	// A check answers with what the daemon says of each path; a deprecated dump is a deprecated checkpoint.
	check := apiv1.Work_builder{Storage: apiv1.StorageWork_builder{Id: "w3", Check: apiv1.CheckpointPaths_builder{Paths: paths[:2]}.Build()}.Build()}.Build()
	deprecate := apiv1.Work_builder{Storage: apiv1.StorageWork_builder{Id: "w4", Deprecate: apiv1.Deprecate_builder{Paths: paths[:2], By: "ada"}.Build()}.Build()}.Build()
	sent = run(t, d, check, deprecate, scan)
	if len(sent) != 3 || len(sent[0].GetStorage().GetWarnings()) != 2 || len(sent[0].GetStorage().GetBlocks()) != 0 || sent[1].GetStorage().GetError() != "" {
		t.Fatalf("check and deprecate: %v", sent)
	}
	if c := sent[2].GetStorage().GetCheckpoints()[0]; c.GetState() != apiv1.CheckpointState_CHECKPOINT_STATE_DEPRECATED || c.GetDeprecation().GetBy() != "ada" {
		t.Errorf("after deprecating: %v", c)
	}

	del := apiv1.Work_builder{Storage: apiv1.StorageWork_builder{Id: "w2", Delete: apiv1.CheckpointPaths_builder{Paths: paths}.Build()}.Build()}.Build()
	sent = run(t, d, del, scan)
	if len(sent) != 2 || sent[0].GetStorage().GetId() != "w2" || sent[0].GetStorage().GetError() != "" {
		t.Fatalf("delete, with one path already gone: %v", sent)
	}
	if left := sent[1].GetStorage().GetCheckpoints(); len(left) != 1 || left[0].GetId() != "lone" {
		t.Errorf("after the delete: %v", left)
	}

	// One container's dump of two is not a checkpoint to restore from.
	serve(t, fakeDaemon{files: d.files, failDump: "sidecar"}, work("web-1", "uid-1", "main", "sidecar"))
	sent = run(t, d, scan)
	if found := sent[0].GetStorage().GetCheckpoints(); len(found) != 2 || found[0].GetId() != "ckpt-1" || found[0].GetState() != apiv1.CheckpointState_CHECKPOINT_STATE_FAILED || found[1].GetState() != apiv1.CheckpointState_CHECKPOINT_STATE_READY {
		t.Errorf("a checkpoint missing a task's dump should be found as failed: %v", found)
	}
}

func TestCheckpointFailures(t *testing.T) {
	for _, tt := range []struct {
		name string
		d    fakeDaemon
		w    *apiv1.Work
		want apiv1.FailureReason
	}{
		{"pod gone", fakeDaemon{}, work("web-0", "uid-0", "main"), apiv1.FailureReason_FAILURE_REASON_NOT_FOUND},
		{"pod replaced under its name", fakeDaemon{}, work("web-1", "uid-0", "main"), apiv1.FailureReason_FAILURE_REASON_ID_MISMATCH},
		{"no such container", fakeDaemon{}, work("web-1", "uid-1", "other"), apiv1.FailureReason_FAILURE_REASON_NOT_FOUND},
		{"one of two dumps fails", fakeDaemon{failDump: "sidecar"}, work("web-1", "uid-1", "main", "sidecar"), apiv1.FailureReason_FAILURE_REASON_INTERNAL},
	} {
		manifest, end := serve(t, tt.d, tt.w)
		if end.GetState() != apiv1.OperationState_OPERATION_STATE_FAILED || end.GetFailureReason() != tt.want || end.GetMessage() == "" {
			t.Errorf("%s: %v", tt.name, end)
		}
		// Only what was written is reported, as part of a failed checkpoint.
		if tt.d.failDump != "" {
			if manifest.GetState() != apiv1.CheckpointState_CHECKPOINT_STATE_FAILED || len(manifest.GetTasks()) != 1 {
				t.Errorf("%s: %v", tt.name, manifest)
			}
		} else if manifest != nil {
			t.Errorf("%s: a checkpoint that wrote nothing must not report one", tt.name)
		}
	}
}

// What the runtime reports of a restore waits for a stream, reaches the spoke as one container of
// the restore, and is then removed.
func TestRestoreReports(t *testing.T) {
	dir := t.TempDir()
	h := testHelper(fakeDaemon{files: &sync.Map{}})
	h.RestoreReports = dir
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Restores(ctx)

	now := time.Now().UTC()
	for _, r := range []restorereport.Report{
		{Operation: "op-1", Task: "uid/main", Outcome: restorereport.Restored, StartedAt: now, DurationMs: 1200, Bytes: 9},
		{Operation: "op-2", Task: "uid/main", Outcome: restorereport.StartedFresh, Error: "criu: no", StartedAt: now, Profile: &profiling.Data{
			Steps: []profiling.Step{{Name: profiling.STEP_PREPARE, Start: now.Add(time.Second), Duration: 1e9}, {Name: "storage read", Start: now.Add(2 * time.Second), Duration: 1e9}},
		}},
		{Operation: "op-3", Task: "uid/main", Outcome: restorereport.Restored, StartedAt: now.Add(-48 * time.Hour)}, // given up
	} {
		if err := restorereport.Write(dir, r); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(1500 * time.Millisecond) // no stream: they wait
	if files, _ := restorereport.Pending(dir); len(files) != 2 {
		t.Fatalf("waiting: %v", files)
	}

	got, acks, closed := make(chan *apiv1.NodeMessage, 4), make(chan uint64, 4), make(chan struct{})
	defer close(closed)
	go h.Serve(ctx, func(m *apiv1.NodeMessage) error {
		if m.GetHello() != nil && !m.GetHello().GetRestoreReports() {
			t.Error("the hello does not say restores are reported")
		}
		if m.HasOperation() {
			got <- m
		}
		return nil
	}, func() (*apiv1.Work, error) {
		select {
		case seq := <-acks:
			return apiv1.Work_builder{Ack: seq}.Build(), nil
		case <-closed:
			return nil, io.EOF
		}
	})

	ops, seqs := map[string]*apiv1.Operation{}, []uint64{}
	for len(ops) < 2 {
		select {
		case m := <-got:
			ops[m.GetOperation().GetId()] = m.GetOperation()
			seqs = append(seqs, m.GetSeq())
		case <-time.After(5 * time.Second):
			t.Fatalf("reported only %v", ops)
		}
	}
	ok, fresh := ops["op-1"], ops["op-2"]
	if ok.GetState() != apiv1.OperationState_OPERATION_STATE_SUCCEEDED || ok.GetStages()[0].GetTaskId() != "uid/main" ||
		ok.GetStages()[0].GetDuration().AsDuration() != 1200*time.Millisecond || ok.GetStages()[0].GetBytes() != 9 {
		t.Errorf("restored: %v", ok)
	}
	if fresh.GetState() != apiv1.OperationState_OPERATION_STATE_FAILED || fresh.GetFailureReason() != apiv1.FailureReason_FAILURE_REASON_STARTED_FRESH ||
		fresh.GetMessage() != "main: the restore failed, so it started fresh: criu: no" ||
		len(fresh.GetStages()) != 2 || fresh.GetStages()[0].GetStartedAt().AsTime() != now || fresh.GetStages()[1].GetError() != "criu: no" {
		t.Errorf("started fresh: %v", fresh)
	}
	if files, _ := restorereport.Pending(dir); len(files) != 2 {
		t.Fatalf("sent reports were removed before the spoke had them: %v", files)
	}
	for _, seq := range seqs {
		acks <- seq
	}
	for range 50 {
		if files, _ := restorereport.Pending(dir); len(files) == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("acknowledged reports were not removed")
}

func TestDumpOpts(t *testing.T) {
	own, err := ownCriuOpts([]string{"PATH=/bin", `CEDANA_CRIU_OPTS={"file_locks": true, "tcp_established": false}`})
	if err != nil {
		t.Fatal(err)
	}
	opts := dumpOpts(own)
	if !opts.GetFileLocks() || opts.GetTcpEstablished() || !opts.GetLeaveRunning() || !opts.GetLinkRemap() {
		t.Errorf("the container's options on the node's defaults: %v", opts)
	}
	if defaultDumpOpts.GetFileLocks() || !defaultDumpOpts.GetTcpEstablished() {
		t.Error("the node's defaults were changed")
	}
	if own, err := ownCriuOpts([]string{"PATH=/bin"}); err != nil || own != nil {
		t.Errorf("no options: %v %v", own, err)
	}
	if own, err := ownCriuOpts([]string{`CEDANA_CRIU_OPTS={"shell_job": true}`, `CEDANA_CRIU_OPTS={"file_locks": true}`}); err != nil || own.GetShellJob() || !own.GetFileLocks() {
		t.Errorf("the image's and the container's: %v, %v", own, err)
	}
	for _, asked := range []string{`{"exec_cmd": ["sh"]}`, `{"configFile": "/x"}`, `{"file_locks": true, "root": "/"}`} {
		if own, err := ownCriuOpts([]string{"CEDANA_CRIU_OPTS=" + asked}); err == nil {
			t.Errorf("%s: taken as %v", asked, own)
		}
	}
	if _, err := ownCriuOpts([]string{"CEDANA_CRIU_OPTS={"}); err == nil {
		t.Error("invalid options were taken")
	}
}

func TestKeepCA(t *testing.T) {
	from, to := filepath.Join(t.TempDir(), "ca.crt"), filepath.Join(t.TempDir(), "etc", "cedana", "spoke-ca.crt")
	if _, err := keepCA(from, to, nil); err == nil {
		t.Error("kept a certificate there is not")
	}
	var kept []byte
	for _, ca := range []string{"one", "one", "two"} {
		if err := os.WriteFile(from, []byte(ca), 0o644); err != nil {
			t.Fatal(err)
		}
		var err error
		if kept, err = keepCA(from, to, kept); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(to); string(got) != ca {
			t.Errorf("kept %q, want %q", got, ca)
		}
	}
}

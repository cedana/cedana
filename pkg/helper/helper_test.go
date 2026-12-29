package helper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/cedana/cedana/pkg/plugins"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// A daemon whose storage holds no manifest.
type noStorage struct{ Daemon }

func (noStorage) ReadPath(context.Context, *daemon.ReadPathReq, ...grpc.CallOption) (io.ReadCloser, error) {
	return nil, errors.New("no such file")
}

func (noStorage) HealthCheck(context.Context, *daemon.HealthCheckReq, ...grpc.CallOption) (*daemon.HealthCheckResp, error) {
	return &daemon.HealthCheckResp{Parts: map[string]*daemon.Part{"cedana": {}}}, nil
}

// stream is a spoke that records what it is sent, and gives the work put on work.
type stream struct {
	mu     sync.Mutex
	sent   []*apiv1.NodeMessage
	health *apiv1.NodeHealth
	told   bool // what the node's cluster is, which a spoke tells first
	stop   chan struct{}
	work   chan *apiv1.Work
}

func (s *stream) send(m *apiv1.NodeMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.HasHealth() { // comes when the check is done, among whatever else is sent then
		s.health = m.GetHealth()
		return nil
	}
	s.sent = append(s.sent, m)
	return nil
}

func (s *stream) recv() (*apiv1.Work, error) {
	if !s.told {
		s.told = true
		return apiv1.Work_builder{About: apiv1.About_builder{CheckpointDir: "/ckpt"}.Build()}.Build(), nil
	}
	select {
	case w := <-s.work:
		return w, nil
	case <-s.stop:
		return nil, io.EOF
	}
}

// serve holds a stream for a until it is stopped, and returns it and its end.
func serve(h *Helper) (*stream, chan error) {
	s := &stream{stop: make(chan struct{}), work: make(chan *apiv1.Work)}
	done := make(chan error, 1)
	go func() { done <- h.Serve(context.Background(), s.send, s.recv) }()
	return s, done
}

func (s *stream) wait(t *testing.T, n int) []*apiv1.NodeMessage {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		s.mu.Lock()
		got := slices.Clone(s.sent)
		s.mu.Unlock()
		if len(got) >= n {
			return got
		}
	}
	t.Fatalf("fewer than %d messages sent", n)
	return nil
}

func TestCheckpointable(t *testing.T) {
	h := &Helper{Daemon: noStorage{}, Node: "c1"}
	h.SetCheckpointable(map[string]string{"13": "", "12": "nightly"}) // before any stream: told after the hello
	s := &stream{stop: make(chan struct{})}
	done := make(chan error)
	go func() { done <- h.Serve(context.Background(), s.send, s.recv) }()
	sent := s.wait(t, 2)
	if !sent[0].HasHello() || !slices.Equal(sent[1].GetCheckpointable().GetWorkloadIds(), []string{"12", "13"}) {
		t.Fatalf("hello, then what the node can checkpoint: %v", sent)
	}
	h.SetCheckpointable(map[string]string{"12": "nightly", "13": ""}) // no change: nothing sent
	h.SetCheckpointable(map[string]string{"12": "nightly"})
	if sent := s.wait(t, 3); !slices.Equal(sent[2].GetCheckpointable().GetWorkloadIds(), []string{"12"}) {
		t.Fatalf("a change is sent at once: %v", sent[2])
	}

	close(s.stop)
	<-done
}

// A daemon that could not load a plugin.
type brokenPlugin struct{ Daemon }

func (brokenPlugin) HealthCheck(context.Context, *daemon.HealthCheckReq, ...grpc.CallOption) (*daemon.HealthCheckResp, error) {
	return &daemon.HealthCheckResp{Results: []*daemon.HealthCheckResult{
		{Name: "criu", Components: []*daemon.HealthCheckComponent{{Name: "features", Errors: []string{"missing"}}}},
		{Name: plugins.LOAD_CHECK, Components: []*daemon.HealthCheckComponent{{Name: "runc", Errors: []string{"another build"}}}},
	}}, nil
}

func TestHealthIsTold(t *testing.T) {
	s, done := serve(&Helper{Daemon: brokenPlugin{}, Node: "c1"})
	s.wait(t, 2) // two hellos: the first lacks the components
	s.mu.Lock()
	checks := s.health.GetChecks()
	s.mu.Unlock()
	if len(checks) != 2 || checks[1].GetPart() != plugins.LOAD_CHECK || checks[1].GetName() != "runc" || checks[1].GetErrors()[0] != "another build" {
		t.Errorf("the node's health: %v", checks)
	}
	close(s.stop)
	<-done
}

// A daemon that is down: a call that waits for it ends with its context.
type noDaemon struct{ Daemon }

func (noDaemon) HealthCheck(ctx context.Context, _ *daemon.HealthCheckReq, _ ...grpc.CallOption) (*daemon.HealthCheckResp, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestStoppedDaemonIsTold(t *testing.T) {
	saved := HEALTH_TIMEOUT
	defer func() { HEALTH_TIMEOUT = saved }()
	HEALTH_TIMEOUT = 20 * time.Millisecond
	h := &Helper{Daemon: noDaemon{}, Node: "c1"}
	if checks := h.health(t.Context(), "").GetChecks(); len(checks) != 1 || checks[0].GetPart() != DAEMON_CHECK || len(checks[0].GetErrors()) != 1 {
		t.Errorf("the health of a node whose daemon is down: %v", checks)
	}
}

// storageDaemon answers storage's check with checks, and counts how often it is asked for.
type storageDaemon struct {
	Daemon
	tried  atomic.Int32
	down   atomic.Bool
	checks []*daemon.HealthCheckComponent
}

func (d *storageDaemon) HealthCheck(_ context.Context, req *daemon.HealthCheckReq, _ ...grpc.CallOption) (*daemon.HealthCheckResp, error) {
	if d.down.Load() {
		return nil, errors.New("connection refused")
	}
	resp := &daemon.HealthCheckResp{Parts: map[string]*daemon.Part{"cedana": {}}}
	if req.GetStorage() != "" {
		d.tried.Add(1)
		resp.Results = []*daemon.HealthCheckResult{{Name: cedana_io.STORAGE_CHECK, Components: d.checks}}
	}
	return resp, nil
}

// Storage is tried with the first health check, and again soon only while it fails; what it was found to
// be is told with each.
func TestStorageTried(t *testing.T) {
	for _, c := range []struct {
		errs  []string
		again bool
	}{{nil, false}, {[]string{"read-only file system"}, true}} {
		d := &storageDaemon{checks: []*daemon.HealthCheckComponent{{Name: "write", Errors: c.errs}}}
		h := &Helper{Daemon: d, Node: "c1", about: apiv1.About_builder{CheckpointDir: "/ckpt"}.Build()}
		var told atomic.Int32
		h.send = func(m *apiv1.NodeMessage) error {
			if checks := m.GetHealth().GetChecks(); len(checks) != 1 || checks[0].GetPart() != cedana_io.STORAGE_CHECK {
				t.Errorf("told: %v", m)
			}
			told.Add(1)
			return nil
		}
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { h.tellHealth(ctx, 10*time.Millisecond, true); close(done) }()
		for told.Load() < 3 {
			time.Sleep(time.Millisecond)
		}
		stop()
		<-done
		if tried := d.tried.Load(); (tried > 1) != c.again {
			t.Errorf("errors %v: storage tried %d times", c.errs, tried)
		}
	}
}

// A daemon that did not answer has not tried the storage: the next check does.
func TestStorageTriedOnceDaemonAnswers(t *testing.T) {
	d := &storageDaemon{checks: []*daemon.HealthCheckComponent{{Name: "write"}}}
	d.down.Store(true)
	h := &Helper{Daemon: d, Node: "c1", about: apiv1.About_builder{CheckpointDir: "/ckpt"}.Build()}
	h.send = func(m *apiv1.NodeMessage) error { d.down.Store(false); return nil }
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go h.tellHealth(ctx, 10*time.Millisecond, true)
	for deadline := time.Now().Add(5 * time.Second); d.tried.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("storage was never tried")
		}
	}
}

// Where the jobs' users write the checkpoints, what matters is what they can do.
func TestUsersWrite(t *testing.T) {
	dir := t.TempDir()
	d := &storageDaemon{checks: []*daemon.HealthCheckComponent{{Name: "write", Errors: []string{"permission denied"}}}}
	h := &Helper{Daemon: d, UsersWrite: true}
	if err := os.Chmod(dir, 0o1777); err != nil {
		t.Fatal(err)
	}
	if checks := h.health(t.Context(), dir).GetChecks(); slices.ContainsFunc(checks, failed) || len(checks[0].GetWarnings()) != 1 {
		t.Errorf("root can't write, but users can: %v", checks)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if checks := h.health(t.Context(), dir).GetChecks(); !slices.ContainsFunc(checks, failed) {
		t.Errorf("only root can write: %v", checks)
	}
}

func TestReportsKeptUntilAcked(t *testing.T) {
	h := &Helper{Daemon: noStorage{}, Node: "c1"}
	ended := apiv1.Operation_builder{Id: "op-1", State: apiv1.OperationState_OPERATION_STATE_SUCCEEDED}.Build()
	h.report(apiv1.NodeMessage_builder{Operation: ended}.Build()) // before any stream: kept

	// The first stream breaks before the spoke acknowledges the report.
	s, done := serve(h)
	sent := s.wait(t, 2)
	if sent[1].GetOperation().GetId() != "op-1" || sent[1].GetSeq() == 0 {
		t.Fatalf("the kept report, numbered, after the hello: %v", sent)
	}
	close(s.stop)
	<-done

	// The next stream has it again; acknowledged, it is not sent on the one after.
	s, done = serve(h)
	sent = s.wait(t, 2)
	if sent[1].GetOperation().GetId() != "op-1" {
		t.Fatalf("a report not acknowledged is sent again: %v", sent)
	}
	s.work <- apiv1.Work_builder{Ack: sent[1].GetSeq()}.Build()
	close(s.stop)
	<-done
	s, done = serve(h)
	s.wait(t, 1)
	time.Sleep(50 * time.Millisecond)
	if got := s.wait(t, 1); len(got) != 1 {
		t.Fatalf("an acknowledged report is not sent again: %v", got)
	}
	close(s.stop)
	<-done
}

// A daemon whose storage holds n checkpoints of one dump each.
type manyCheckpoints struct {
	noStorage
	n int
}

func (d manyCheckpoints) ListPath(context.Context, *daemon.ListPathReq, ...grpc.CallOption) (*daemon.ListPathResp, error) {
	resp := &daemon.ListPathResp{}
	for i := range d.n {
		resp.Entries = append(resp.Entries, &daemon.PathEntry{Name: fmt.Sprintf("dump-%04d%s", i, manifest.Suffix)})
	}
	return resp, nil
}

func (manyCheckpoints) ReadPath(_ context.Context, req *daemon.ReadPathReq, _ ...grpc.CallOption) (io.ReadCloser, error) {
	data, _ := protojson.Marshal(&daemon.Manifest{Name: strings.TrimSuffix(path.Base(req.GetPath()), manifest.Suffix), Path: req.GetPath()})
	return io.NopCloser(bytes.NewReader(data)), nil
}

// unreadable is storage that lists its files and then fails.
type unreadable struct{ manyCheckpoints }

func (unreadable) ReadPath(context.Context, *daemon.ReadPathReq, ...grpc.CallOption) (io.ReadCloser, error) {
	return nil, status.Error(codes.Unavailable, "stale file handle")
}

func TestScanPaged(t *testing.T) {
	h := &Helper{Daemon: manyCheckpoints{n: 2*SCAN_PAGE + 1}, Node: "c1"}
	s, done := serve(h)
	s.wait(t, 1)
	s.work <- apiv1.Work_builder{Storage: apiv1.StorageWork_builder{Id: "scan-1", Scan: proto.String("/dir")}.Build()}.Build()
	sent := s.wait(t, 4)[1:]
	for i, m := range sent {
		r := m.GetStorage()
		want := SCAN_PAGE
		if i == 2 {
			want = 1
		}
		if r.GetId() != "scan-1" || r.GetDirectory() != "/dir" || len(r.GetCheckpoints()) != want || r.GetMore() != (i < 2) {
			t.Fatalf("page %d: id %q, %d checkpoints, more %v", i, r.GetId(), len(r.GetCheckpoints()), r.GetMore())
		}
	}
	close(s.stop)
	<-done
}

// A daemon whose storage cannot list what it holds, as CSX.
type unlistable struct{ noStorage }

func (unlistable) ListPath(context.Context, *daemon.ListPathReq, ...grpc.CallOption) (*daemon.ListPathResp, error) {
	return nil, status.Error(codes.Unimplemented, "cannot list")
}

// forgedManifests is storage whose manifests a user wrote: each file's says it is of checkpoint c-1,
// or with unlabelled, that it is that dump.
type forgedManifests struct {
	noStorage
	files      []string
	unlabelled bool
}

func (d forgedManifests) ListPath(context.Context, *daemon.ListPathReq, ...grpc.CallOption) (*daemon.ListPathResp, error) {
	resp := &daemon.ListPathResp{}
	for _, f := range d.files {
		resp.Entries = append(resp.Entries, &daemon.PathEntry{Name: f})
	}
	return resp, nil
}

func (d forgedManifests) ReadPath(context.Context, *daemon.ReadPathReq, ...grpc.CallOption) (io.ReadCloser, error) {
	m := &daemon.Manifest{Name: "c-1", Path: "/etc", Labels: map[string]string{manifest.LabelCheckpoint: "c-1"}}
	if d.unlabelled {
		m.Labels = nil
	}
	data, _ := protojson.Marshal(m)
	return io.NopCloser(bytes.NewReader(data)), nil
}

// A dump in "cedana://" itself is where the engine wrote it.
func TestUnder(t *testing.T) {
	for dir, want := range map[string]string{
		"/ckpt": "/ckpt/a.tar", "/ckpt/": "/ckpt/a.tar", "s3://b/dir/": "s3://b/dir/a.tar", "cedana://": "cedana:///a.tar",
	} {
		if got := under(dir, "a.tar"); got != want {
			t.Errorf("under(%s) = %s, want %s", dir, got, want)
		}
	}
}

func TestScanForged(t *testing.T) {
	h := &Helper{Daemon: forgedManifests{files: []string{"c-1.tar.manifest.json", "c-1-main.manifest.json", "c-2.tar.manifest.json", "c-11.manifest.json", "x-c-1.manifest.json"}}, Node: "n"}
	var got *apiv1.StorageResult
	h.storage(t.Context(), apiv1.StorageWork_builder{Scan: proto.String("/dir")}.Build(), func(m *apiv1.NodeMessage) error { got = m.GetStorage(); return nil })
	if len(got.GetCheckpoints()) != 1 || len(got.GetCheckpoints()[0].GetTasks()) != 2 {
		t.Fatalf("a manifest is of the checkpoint its file is named by: %v", got)
	}
	for i, want := range []string{"/dir/c-1-main", "/dir/c-1.tar"} {
		if path := got.GetCheckpoints()[0].GetTasks()[i].GetPath(); path != want {
			t.Errorf("dump at %s, want where its manifest is, %s", path, want)
		}
	}

	h.Daemon = forgedManifests{files: []string{"c-1.tar.manifest.json", "c-2.tar.manifest.json"}, unlabelled: true}
	h.storage(t.Context(), apiv1.StorageWork_builder{Scan: proto.String("/dir")}.Build(), func(m *apiv1.NodeMessage) error { got = m.GetStorage(); return nil })
	if len(got.GetCheckpoints()) != 1 || got.GetCheckpoints()[0].GetTasks()[0].GetPath() != "/dir/c-1.tar" {
		t.Errorf("a dump that nobody labelled is the one its file is named by: %v", got)
	}
}

// A storage that cannot be listed is answered unlisted, never as an empty directory.
func TestScanUnlisted(t *testing.T) {
	h := &Helper{Daemon: unlistable{}, Node: "c1"}
	s, done := serve(h)
	s.wait(t, 1)
	s.work <- apiv1.Work_builder{Storage: apiv1.StorageWork_builder{Id: "scan-1", Scan: proto.String("csx://")}.Build()}.Build()
	r := s.wait(t, 2)[1].GetStorage()
	if !r.GetUnlisted() || r.GetError() != "" || r.GetMore() {
		t.Fatalf("unlisted %v, error %q, more %v", r.GetUnlisted(), r.GetError(), r.GetMore())
	}
	close(s.stop)
	<-done
}

// The last manifest is deliberately unavailable until the spoke receives the first page.
type slowScan struct {
	manyCheckpoints
	release chan struct{}
}

func (d slowScan) ReadPath(ctx context.Context, req *daemon.ReadPathReq, opts ...grpc.CallOption) (io.ReadCloser, error) {
	if strings.Contains(req.GetPath(), fmt.Sprintf("dump-%04d", d.n-1)) {
		select {
		case <-d.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return d.manyCheckpoints.ReadPath(ctx, req, opts...)
}

func TestScanStreams(t *testing.T) {
	release := make(chan struct{})
	h := Helper{Daemon: slowScan{manyCheckpoints{n: SCAN_PAGE + 2}, release}, Node: "n"}
	page := make(chan bool, 2)
	h.send = func(msg *apiv1.NodeMessage) error { page <- msg.GetStorage().GetMore(); return nil }
	go h.storage(t.Context(), apiv1.StorageWork_builder{Scan: proto.String("/dir")}.Build(), h.send)
	select {
	case more := <-page:
		if !more {
			t.Error("expected a partial page")
		}
	case <-time.After(2 * time.Second):
		t.Error("no page before the last manifest")
	}
	close(release)
	select {
	case more := <-page:
		if more {
			t.Error("expected a final page")
		}
	case <-time.After(2 * time.Second):
		t.Error("missing final page")
	}
}

// A dumper that holds until its checkpoint is cancelled.
type heldDump struct{}

func (heldDump) Dump(ctx context.Context, _ *apiv1.Operation, _ *apiv1.CheckpointWork) ([]Dumped, []*apiv1.Stage, error) {
	<-ctx.Done()
	return nil, nil, ctx.Err()
}

func TestCheckpointCancelled(t *testing.T) {
	h := &Helper{Daemon: noStorage{}, Dumper: heldDump{}, Node: "c1"}
	s, done := serve(h)
	s.wait(t, 1)
	op := apiv1.Operation_builder{Id: "op-1", State: apiv1.OperationState_OPERATION_STATE_RUNNING}.Build()
	s.work <- apiv1.Work_builder{Operation: op, Checkpoint: apiv1.CheckpointWork_builder{CheckpointId: "c-1"}.Build()}.Build()
	s.work <- apiv1.Work_builder{Operation: op, Cancel: proto.Bool(true)}.Build()
	var got *apiv1.Operation
	for n := 2; got == nil; n++ {
		got = s.wait(t, n)[n-1].GetOperation()
	}
	if got.GetState() != apiv1.OperationState_OPERATION_STATE_CANCELLED ||
		got.GetFailureReason() != apiv1.FailureReason_FAILURE_REASON_UNSPECIFIED || got.GetMessage() != "" {
		t.Errorf("a cancel is not a failure: %v, %v, %q", got.GetState(), got.GetFailureReason(), got.GetMessage())
	}
	close(s.stop)
	<-done
}

// saysDump is a dumper that passes on where a user says the dump is.
type saysDump struct{ paths []string }

func (d saysDump) Dump(_ context.Context, _ *apiv1.Operation, work *apiv1.CheckpointWork) ([]Dumped, []*apiv1.Stage, error) {
	task := work.GetWorkload().GetExecutions()[0].GetTasks()[0]
	return []Dumped{{Task: task, Resp: &daemon.DumpResp{Paths: d.paths}}}, nil, nil
}

func TestDumpIsTheCheckpoints(t *testing.T) {
	for _, tc := range []struct {
		paths []string
		taken bool
	}{
		{[]string{"/ckpt/c-1"}, true},
		{[]string{"/ckpt/c-1.tar.lz4"}, true},
		{[]string{"cedana:///c-1.tar"}, true},
		{[]string{"/ckpt/c-2.tar"}, false}, // another's
		{[]string{"/ckpt/c-1/.."}, false},
		{nil, false},
	} {
		h := &Helper{Daemon: forgedManifests{}, Dumper: saysDump{tc.paths}, Node: "c1"}
		s, done := serve(h)
		s.wait(t, 1)
		workload := apiv1.Workload_builder{Id: "7", Executions: []*apiv1.Execution{apiv1.Execution_builder{Tasks: []*apiv1.Task{apiv1.Task_builder{Id: "7.batch"}.Build()}}.Build()}}.Build()
		s.work <- apiv1.Work_builder{
			Operation:  apiv1.Operation_builder{Id: "op-1", State: apiv1.OperationState_OPERATION_STATE_RUNNING}.Build(),
			Checkpoint: apiv1.CheckpointWork_builder{CheckpointId: "c-1", Workload: workload}.Build(),
		}.Build()
		var op *apiv1.Operation
		var c *apiv1.Checkpoint
		for n := 2; op == nil; n++ {
			m := s.wait(t, n)[n-1]
			op = m.GetOperation()
			if m.HasCheckpoint() {
				c = m.GetCheckpoint()
			}
		}
		if (op.GetState() == apiv1.OperationState_OPERATION_STATE_SUCCEEDED) != tc.taken || (c != nil) != tc.taken {
			t.Errorf("%q: %v (%s), %v", tc.paths, op.GetState(), op.GetMessage(), c)
		}
		if tc.taken && c.GetTasks()[0].GetPath() != tc.paths[0] {
			t.Errorf("%q is reported to be at %q", tc.paths[0], c.GetTasks()[0].GetPath())
		}
		close(s.stop)
		<-done
	}
}

func TestTellGPUs(t *testing.T) {
	calls := 0
	h := &Helper{Daemon: noStorage{}, Node: "n1", GPUs: func(context.Context) ([]*apiv1.Gpu, error) {
		if calls++; calls == 1 {
			return nil, errors.New("the driver is not loaded yet")
		}
		return []*apiv1.Gpu{apiv1.Gpu_builder{Uuid: "GPU-1"}.Build()}, nil
	}}
	sent := make(chan *apiv1.NodeMessage, 1)
	h.send = func(msg *apiv1.NodeMessage) error { sent <- msg; return nil }
	h.tellGPUs(t.Context(), time.Millisecond)
	gpus := (<-sent).GetHello().GetGpus()
	if len(gpus) != 1 || gpus[0].GetUuid() != "GPU-1" {
		t.Errorf("the hello has the GPUs once the driver answers: %v", gpus)
	}
}

// The labels a checkpoint is asked for with are kept in its dumps' manifests, so a scan of storage
// finds them again.
func TestCheckpointLabelsInManifest(t *testing.T) {
	op := apiv1.Operation_builder{Id: "op1"}.Build()
	task := apiv1.Task_builder{Id: "t1", Name: "sim"}.Build()
	work := apiv1.CheckpointWork_builder{CheckpointId: "c1", CheckpointName: "sim-d1",
		Labels: map[string]string{"cedana.ai/run": "r1", "cedana.ai/depth": "1"}}.Build()
	m := daemon.Manifest_builder{Name: "sim-d1", Path: "/dir/c1", Labels: Labels(op, work, task, "n")}.Build()
	cs := checkpointsOf("n", []*daemon.Manifest{m})
	if len(cs) != 1 || cs[0].GetId() != "c1" || cs[0].GetLabels()["cedana.ai/run"] != "r1" || cs[0].GetLabels()["cedana.ai/depth"] != "1" {
		t.Fatalf("checkpoints %v", cs)
	}
	// Asked for with none, a manifest keeps none.
	if l := Labels(op, apiv1.CheckpointWork_builder{CheckpointId: "c2"}.Build(), task, "n"); l[manifest.LabelLabels] != "" {
		t.Errorf("labels %v", l)
	}
}

// A dump deleted with its manifest kept is a deleted checkpoint, which takes no room.
func TestDeletedManifest(t *testing.T) {
	op, task := apiv1.Operation_builder{Id: "op1"}.Build(), apiv1.Task_builder{Id: "t1"}.Build()
	labels := Labels(op, apiv1.CheckpointWork_builder{CheckpointId: "c1", CheckpointName: "sim"}.Build(), task, "n")
	m := daemon.Manifest_builder{Name: "sim", Path: "/dir/c1", Size: 100, Labels: labels, DeletedAt: 1}.Build()
	cs := checkpointsOf("n", []*daemon.Manifest{m})
	if len(cs) != 1 || cs[0].GetState() != apiv1.CheckpointState_CHECKPOINT_STATE_DELETED || cs[0].GetSizeBytes() != 0 || cs[0].GetTasks()[0].GetSizeBytes() != 0 {
		t.Fatalf("checkpoints %v", cs)
	}
}

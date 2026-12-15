package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/containerd"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/k8s"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/runc"
	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/cedana/cedana/pkg/profiling"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
)

// A node with one pod, team/web-1 (uid-1), of containers "main" and "sidecar".
type fakeDaemon struct{ failDump string }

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
	data := &profiling.Data{Name: "dump", Components: []*profiling.Data{{Name: "criu", Duration: 5e9, IO: 100}}}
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
	return &daemon.DumpResp{Paths: []string{req.GetDir() + "/" + req.GetName()}, Checksum: "sha256:abc"}, data, nil
}

func work(pod, uid string, tasks ...string) *apiv1.Work {
	exec := apiv1.Execution_builder{Id: uid, Name: pod}.Build()
	for _, t := range tasks {
		exec.SetTasks(append(exec.GetTasks(), apiv1.Task_builder{Id: uid + "/" + t, Name: t}.Build()))
	}
	return apiv1.Work_builder{
		Operation: apiv1.Operation_builder{Id: "op-1"}.Build(),
		Checkpoint: apiv1.CheckpointWork_builder{
			CheckpointId: "ckpt-1", CheckpointName: "web", Storage: "s3://bucket",
			Workload: apiv1.Workload_builder{Namespace: "team", Name: "web", Executions: []*apiv1.Execution{exec}}.Build(),
		}.Build(),
	}.Build()
}

// serve gives the agent one piece of work and returns what it reported after its hello.
func serve(t *testing.T, d fakeDaemon, w *apiv1.Work) (manifest *apiv1.Checkpoint, end *apiv1.Operation) {
	t.Helper()
	a := &Agent{Daemon: d, Node: "n1", ContainerName: func(bundle string) (string, error) { return bundle, nil }}
	var sent []*apiv1.NodeMessage
	pending := []*apiv1.Work{w}
	err := a.Serve(context.Background(),
		func(m *apiv1.NodeMessage) error { sent = append(sent, m); return nil },
		func() (*apiv1.Work, error) {
			if len(pending) == 0 {
				return nil, io.EOF
			}
			w := pending[0]
			pending = nil
			return w, nil
		})
	if err != io.EOF {
		t.Fatal(err)
	}
	if len(sent) == 0 || sent[0].GetHello().GetNode() != "n1" {
		t.Fatalf("the first message should be the hello: %v", sent)
	}
	for _, m := range sent[1:] {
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
	manifest, end := serve(t, fakeDaemon{}, work("web-1", "uid-1", "main", "sidecar"))
	if end.GetState() != apiv1.OperationState_OPERATION_STATE_SUCCEEDED || len(end.GetStages()) != 2 {
		t.Errorf("end: %v", end)
	}
	if s := end.GetStages()[0]; s.GetName() != "criu" || s.GetDuration().AsDuration().Seconds() != 5 || s.GetBytes() != 100 || s.GetTaskId() == "" {
		t.Errorf("stage: %v", s)
	}
	if manifest.GetId() != "ckpt-1" || manifest.GetName() != "web" || len(manifest.GetTasks()) != 2 {
		t.Fatalf("manifest: %v", manifest)
	}
	for _, task := range manifest.GetTasks() {
		if task.GetPath() != "s3://bucket/ckpt-1-"+task.GetTaskName() || task.GetNode() != "n1" || task.GetChecksum() != "sha256:abc" {
			t.Errorf("task checkpoint: %v", task)
		}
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
		if manifest != nil {
			t.Errorf("%s: a failed checkpoint must not report a manifest", tt.name)
		}
	}
}

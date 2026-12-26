package machine

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
	"github.com/cedana/cedana/pkg/helper"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/utils"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeDaemon has one job, "train", and records the dumps it is asked for.
type fakeDaemon struct {
	helper.Daemon
	running bool
	dumps   []*daemon.DumpReq
}

func (d *fakeDaemon) Get(_ context.Context, req *daemon.GetReq, _ ...grpc.CallOption) (*daemon.GetResp, error) {
	if req.JID != "train" {
		return nil, utils.GRPCErrorColored(status.Errorf(codes.NotFound, "job %s not found", req.JID)) // as the client does
	}
	return &daemon.GetResp{Job: &daemon.Job{JID: "train", Type: "process", State: &daemon.ProcessState{IsRunning: d.running, StartTime: 1700}}}, nil
}

func (d *fakeDaemon) Dump(_ context.Context, req *daemon.DumpReq, _ ...grpc.CallOption) (*daemon.DumpResp, *profiling.Data, error) {
	d.dumps = append(d.dumps, req)
	return &daemon.DumpResp{Paths: []string{req.Dir + "/" + req.Name}}, nil, nil
}

func work(execution string) *apiv1.CheckpointWork {
	task := apiv1.Task_builder{Id: "train", Name: "train", Node: "box"}.Build()
	return apiv1.CheckpointWork_builder{
		CheckpointId: "cp-1", CheckpointDir: "cedana://ckpt",
		Workload: apiv1.Workload_builder{Id: "train", Namespace: "alice", Kind: "job", Executions: []*apiv1.Execution{
			apiv1.Execution_builder{Id: execution, Name: "train", Tasks: []*apiv1.Task{task}}.Build(),
		}}.Build(),
	}.Build()
}

func TestDump(t *testing.T) {
	d := &fakeDaemon{running: true}
	jobs := &Jobs{Daemon: d, Node: "box"}
	ctx := context.Background()
	op := apiv1.Operation_builder{Id: "op-1", Trigger: apiv1.Trigger_TRIGGER_MANUAL}.Build()
	dumped, _, err := jobs.Dump(ctx, op, work("train.1700"))
	if err != nil || len(dumped) != 1 || dumped[0].Task.GetId() != "train" {
		t.Fatalf("dump: %v %v", dumped, err)
	}
	req := d.dumps[0]
	if req.GetDetails().GetJID() != "train" || req.GetName() != "cp-1" || req.GetDir() != "cedana://ckpt" || !req.GetCriu().GetLeaveRunning() ||
		req.GetLabels()[manifest.LabelOperation] != "op-1" || req.GetLabels()[manifest.LabelNode] != "box" {
		t.Errorf("asked the daemon: %v", req)
	}
	// Preempted, the job is stopped by its dump.
	op.SetTrigger(apiv1.Trigger_TRIGGER_PREEMPTION)
	if _, _, err := jobs.Dump(ctx, op, work("train.1700")); err != nil || d.dumps[1].GetCriu().GetLeaveRunning() {
		t.Errorf("preempted: %v %v", d.dumps[1], err)
	}

	for name, c := range map[string]struct {
		running bool
		work    *apiv1.CheckpointWork
		want    string
	}{
		"another run": {true, work("train.1600"), "job train runs as train.1700 now, not train.1600"},
		"not running": {false, work("train.1700"), "job train is not running"},
		"no such job": {true, apiv1.CheckpointWork_builder{Workload: apiv1.Workload_builder{Id: "gone", Executions: work("x").GetWorkload().GetExecutions()}.Build()}.Build(), "no job gone on box"},
	} {
		d.running = c.running
		if _, _, err := jobs.Dump(ctx, op, c.work); err == nil || err.Error() != c.want {
			t.Errorf("%s: %v, want %s", name, err, c.want)
		}
	}
	if len(d.dumps) != 2 {
		t.Errorf("dumped %d times", len(d.dumps))
	}
}

// The helper signs in on the spoke's socket, keeps its session until shortly before it ends, and
// signs in again once the spoke refuses it.
func TestSession(t *testing.T) {
	dir, err := os.MkdirTemp("", "machine")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "spoke.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	signIns := 0
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/session" {
			http.NotFound(w, r)
			return
		}
		signIns++
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "cedana-session:" + string(rune('a'+signIns)), "expires_at": time.Now().Add(12 * time.Hour)})
	})}
	go srv.Serve(l)
	defer srv.Close()

	s := &Session{Socket: path}
	ctx := context.Background()
	md, err := s.GetRequestMetadata(ctx)
	if err != nil || md["authorization"] != "Bearer cedana-session:b" {
		t.Fatalf("metadata: %v %v", md, err)
	}
	if token, _ := s.Token(ctx); token != "cedana-session:b" || signIns != 1 {
		t.Errorf("kept: %s after %d sign-ins", token, signIns)
	}
	s.Refused("cedana-session:b")
	if token, _ := s.Token(ctx); token != "cedana-session:c" {
		t.Errorf("after a refusal: %s", token)
	}

	if _, _, err := SignIn(ctx, filepath.Join(dir, "none.sock")); err == nil {
		t.Error("signed in with no spoke")
	}
}

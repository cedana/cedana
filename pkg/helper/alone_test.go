package helper

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
	"github.com/cedana/cedana/pkg/restorereport"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// What a node has to say outlives its helper: the next one delivers it, and forgets it only then.
func TestStateOutlivesHelper(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	h := &Helper{Daemon: noStorage{}, Node: "c1", State: state}
	h.LoadReports() // nothing yet
	if h.About() != nil {
		t.Error("About, before the spoke told")
	}
	s, done := serve(h)
	s.wait(t, 1)
	s.work <- apiv1.Work_builder{About: apiv1.About_builder{ClusterId: "c1", CheckpointDir: "/ckpt"}.Build()}.Build()
	close(s.stop)
	<-done
	h.report(apiv1.NodeMessage_builder{Operation: apiv1.Operation_builder{Id: "op-1"}.Build()}.Build())
	h.report(apiv1.NodeMessage_builder{Operation: apiv1.Operation_builder{Id: "op-2"}.Build()}.Build())

	stale := filepath.Join(state, "00000000000000000001"+reportSuffix)
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-KEPT_REPORTS_FOR - time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	h = &Helper{Daemon: noStorage{}, Node: "c1", State: state}
	h.LoadReports()
	if about := h.About(); about.GetClusterId() != "c1" || about.GetCheckpointDir() != "/ckpt" {
		t.Errorf("About: %v", about)
	}
	s, done = serve(h)
	sent := s.wait(t, 3)[1:]
	if len(sent) != 2 || sent[0].GetOperation().GetId() != "op-1" || sent[1].GetOperation().GetId() != "op-2" {
		t.Fatalf("the reports kept, in order: %v", sent)
	}
	s.work <- apiv1.Work_builder{Ack: sent[0].GetSeq()}.Build()
	s.work <- apiv1.Work_builder{Ack: sent[1].GetSeq()}.Build()
	close(s.stop)
	<-done
	if left, _ := filepath.Glob(filepath.Join(state, "*"+reportSuffix)); len(left) != 0 {
		t.Errorf("reports left on disk after they were delivered: %v", left)
	}
}

func TestNewest(t *testing.T) {
	h := &Helper{Daemon: manyCheckpoints{n: 3 * SCAN_PARALLELISM}, Node: "c1"}
	whichever := func(*daemon.Manifest) bool { return true }
	all := func(string) bool { return true }
	last := fmt.Sprintf("dump-%04d", 3*SCAN_PARALLELISM-1)
	if m, err := h.Newest(t.Context(), "/dir", all, whichever); err != nil || m.GetName() != last || m.GetPath() != "/dir/"+last {
		t.Errorf("newest: %v, %v, want %s", m, err, last)
	}
	if m, err := h.Newest(t.Context(), "/dir", all, func(m *daemon.Manifest) bool { return m.GetName() <= "dump-0007" }); err != nil || m.GetName() != "dump-0007" {
		t.Errorf("newest of those that match: %v, %v", m, err)
	}
	if _, err := h.Newest(t.Context(), "/dir", all, func(*daemon.Manifest) bool { return false }); !errors.Is(err, ErrNone) {
		t.Errorf("none matches: %v", err)
	}
	first := func(path string) bool { return strings.HasPrefix(path, "/dir/dump-0000") }
	if m, err := h.Newest(t.Context(), "/dir", first, whichever); err != nil || m.GetName() != "dump-0000" {
		t.Errorf("newest of those it may be: %v, %v", m, err)
	}
	// Not knowing is not the same as none: a job must not start afresh for it.
	h.Daemon = unlistable{}
	if _, err := h.Newest(t.Context(), "csx://", all, whichever); err == nil || errors.Is(err, ErrNone) {
		t.Errorf("a storage that can't be listed: %v", err)
	}
	h.Daemon = unreadable{manyCheckpoints{n: 1}}
	if _, err := h.Newest(t.Context(), "/dir", all, whichever); err == nil || errors.Is(err, ErrNone) {
		t.Errorf("a manifest that can't be read: %v", err)
	}
}

// The report of a restore the node started itself says all the spoke would have known.
func TestRestoreStartedHere(t *testing.T) {
	began := time.Now().Add(-time.Minute)
	op := restoreOperation(restorereport.Report{
		Operation: "op-1", Task: "12.batch", Outcome: restorereport.Restored, StartedAt: began, DurationMs: 1500,
		Started: `{"id":"other","workloadId":"12","checkpointId":"ck","trigger":"TRIGGER_DECLARATIVE","createdAt":"2026-12-25T00:00:00Z"}`,
	})
	if op.GetId() != "op-1" || op.GetWorkloadId() != "12" || op.GetCheckpointId() != "ck" || !op.HasCreatedAt() ||
		op.GetState() != apiv1.OperationState_OPERATION_STATE_SUCCEEDED || !op.GetFinishedAt().AsTime().Equal(timestamppb.New(began.Add(1500*time.Millisecond)).AsTime()) {
		t.Errorf("the operation: %v", op)
	}
}

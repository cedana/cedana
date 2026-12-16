package nodeagent

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
	"google.golang.org/grpc"
)

// A daemon whose storage holds no manifest.
type noStorage struct{ Daemon }

func (noStorage) ReadPath(context.Context, *daemon.ReadPathReq, ...grpc.CallOption) (io.ReadCloser, error) {
	return nil, errors.New("no such file")
}

func (noStorage) HealthCheck(context.Context, *daemon.HealthCheckReq, ...grpc.CallOption) (*daemon.HealthCheckResp, error) {
	return &daemon.HealthCheckResp{}, nil
}

// stream is a spoke that records what it is sent and never gives work.
type stream struct {
	mu   sync.Mutex
	sent []*apiv1.NodeMessage
	stop chan struct{}
}

func (s *stream) send(m *apiv1.NodeMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, m)
	return nil
}

func (s *stream) recv() (*apiv1.Work, error) {
	<-s.stop
	return nil, io.EOF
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
	a := &Agent{Daemon: noStorage{}, Node: "c1"}
	a.SetCheckpointable([]string{"13", "12"}) // before any stream: told after the hello
	s := &stream{stop: make(chan struct{})}
	done := make(chan error)
	go func() { done <- a.Serve(context.Background(), s.send, s.recv) }()
	sent := s.wait(t, 2)
	if !sent[0].HasHello() || !slices.Equal(sent[1].GetCheckpointable().GetWorkloadIds(), []string{"12", "13"}) {
		t.Fatalf("hello, then what the node can checkpoint: %v", sent)
	}
	a.SetCheckpointable([]string{"12", "13"}) // no change: nothing sent
	a.SetCheckpointable([]string{"12"})
	if sent := s.wait(t, 3); !slices.Equal(sent[2].GetCheckpointable().GetWorkloadIds(), []string{"12"}) {
		t.Fatalf("a change is sent at once: %v", sent[2])
	}

	close(s.stop)
	<-done
}

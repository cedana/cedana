// Package machine is a single machine's helper: the shared one (pkg/helper), dumping the jobs
// of the machine's daemon, beside the machine's spoke. It proves who it is the way every user of
// the machine does: it signs in on the spoke's Unix socket, whose peer the kernel names (root,
// here), and uses the session it is given.
package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
	"buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/client"
	"github.com/cedana/cedana/pkg/helper"
	"github.com/cedana/cedana/pkg/metrics"
	"github.com/cedana/cedana/pkg/profiling"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Daemon is the daemon's client as the helper uses it: to reach storage, and to find and dump jobs.
type Daemon interface {
	helper.Daemon
	Get(ctx context.Context, args *daemon.GetReq, opts ...grpc.CallOption) (*daemon.GetResp, error)
	Dump(ctx context.Context, args *daemon.DumpReq, opts ...grpc.CallOption) (*daemon.DumpResp, *profiling.Data, error)
}

var _ Daemon = (*client.Client)(nil)

// Jobs dumps the daemon's jobs.
type Jobs struct {
	Daemon Daemon
	Node   string
}

// ExecutionID names one run of a job, as the spoke does: the job and when its process started.
func ExecutionID(j *daemon.Job) string {
	return j.GetJID() + "." + strconv.FormatUint(j.GetState().GetStartTime(), 10)
}

// Dump dumps the job of the work, leaving it running unless it is being preempted.
func (j *Jobs) Dump(ctx context.Context, op *apiv1.Operation, work *apiv1.CheckpointWork) ([]helper.Dumped, []*apiv1.Stage, error) {
	started := time.Now()
	ctx = metrics.WithOperation(ctx, op.GetId()) // the daemon's spans and logs name the operation
	w := work.GetWorkload()
	if len(w.GetExecutions()) != 1 || len(w.GetExecutions()[0].GetTasks()) != 1 {
		return nil, nil, helper.Failed(apiv1.FailureReason_FAILURE_REASON_INTERNAL, "the work names more than the one task of one run of a job")
	}
	exec := w.GetExecutions()[0]
	task := exec.GetTasks()[0]
	jid := w.GetId()
	resp, err := j.Daemon.Get(ctx, &daemon.GetReq{JID: jid})
	if status.Code(err) == codes.NotFound {
		return nil, nil, helper.Failed(apiv1.FailureReason_FAILURE_REASON_NOT_FOUND, "no job %s on %s", jid, j.Node)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get job %s: %w", jid, err)
	}
	job := resp.GetJob()
	if !job.GetState().GetIsRunning() {
		return nil, nil, helper.Failed(apiv1.FailureReason_FAILURE_REASON_NOT_CHECKPOINTABLE, "job %s is not running", jid)
	}
	if run := ExecutionID(job); run != exec.GetId() {
		return nil, nil, helper.Failed(apiv1.FailureReason_FAILURE_REASON_ID_MISMATCH, "job %s runs as %s now, not %s", jid, run, exec.GetId())
	}
	req := &daemon.DumpReq{
		Name: work.GetCheckpointId(), Dir: work.GetCheckpointDir(), Details: &daemon.Details{JID: proto.String(jid)},
		Criu:   &criu.CriuOpts{LeaveRunning: proto.Bool(op.GetTrigger() != apiv1.Trigger_TRIGGER_PREEMPTION)},
		Labels: helper.Labels(op, work, task, j.Node),
	}
	dumped, data, err := j.Daemon.Dump(metrics.WithTask(ctx, task.GetId()), req)
	stages := helper.StagesOf(op.GetId(), data, task.GetId(), started)
	if err != nil {
		return nil, stages, err
	}
	return []helper.Dumped{{Task: task, Resp: dumped}}, stages, nil
}

// SignIn asks the spoke, on its Unix socket at path, for a session for this process's user, and
// says when it ends.
func SignIn(ctx context.Context, path string) (string, time.Time, error) {
	c := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true, // this one request is all it is for
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://spoke/session", nil)
	if err != nil {
		return "", time.Time{}, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sign in to the spoke: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", time.Time{}, fmt.Errorf("sign in to the spoke: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	var session struct {
		Token   string    `json:"token"`
		Expires time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&session); err != nil {
		return "", time.Time{}, fmt.Errorf("sign in to the spoke: %w", err)
	}
	if session.Token == "" {
		return "", time.Time{}, errors.New("sign in to the spoke: no token in its answer")
	}
	return session.Token, session.Expires, nil
}

// SESSION_RENEW_BEFORE is how long before a session ends the helper signs in again.
const SESSION_RENEW_BEFORE = time.Hour

// Session is the helper's session with the spoke, signed in for on its socket and used for every
// call until shortly before it ends.
type Session struct {
	Socket string

	mu      sync.Mutex
	token   string
	renewAt time.Time
}

// Token returns the session's token, signing in again when there is none or it ends soon.
func (s *Session) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && time.Now().Before(s.renewAt) {
		return s.token, nil
	}
	token, expires, err := SignIn(ctx, s.Socket)
	if err != nil {
		return "", err
	}
	s.token, s.renewAt = token, expires.Add(-SESSION_RENEW_BEFORE)
	return token, nil
}

// Refused drops token, which the spoke refused (it lost its session key): the next call signs in
// again.
func (s *Session) Refused(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == token {
		s.token = ""
	}
}

func (s *Session) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	token, err := s.Token(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]string{"authorization": "Bearer " + token}, nil
}

func (s *Session) RequireTransportSecurity() bool { return true }

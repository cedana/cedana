// Package helper is a node's side of the stream to its cluster's spoke: it takes the checkpoint
// work the spoke sends, has its platform's Dumper dump the tasks on this node, and reports how it
// went. It also does the spoke's work in checkpoint storage, sends the restores the node's runtime
// reports, and serves the door through which the node reaches the spoke. Its
// platforms each fill in what is theirs: how their tasks are dumped, and how the node proves itself.
package helper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"buf.build/gen/go/cedana/cedana/grpc/go/propagator/v1/propagatorv1grpc"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
	"github.com/cedana/cedana/pkg/client"
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/logging"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/cedana/cedana/pkg/metrics"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/restorereport"
	"github.com/cedana/cedana/pkg/version"
	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Reaches checkpoint storage, and says what is installed on this node. The daemon's client.
type Daemon interface {
	ListPath(ctx context.Context, args *daemon.ListPathReq, opts ...grpc.CallOption) (*daemon.ListPathResp, error)
	ReadPath(ctx context.Context, args *daemon.ReadPathReq, opts ...grpc.CallOption) (io.ReadCloser, error)
	DeletePath(ctx context.Context, args *daemon.DeletePathReq, opts ...grpc.CallOption) (*daemon.DeletePathResp, error)
	Compatibility(ctx context.Context, args *daemon.CompatibilityReq, opts ...grpc.CallOption) (*daemon.CompatibilityResp, error)
	Deprecate(ctx context.Context, args *daemon.DeprecateReq, opts ...grpc.CallOption) (*daemon.DeprecateResp, error)
	HealthCheck(ctx context.Context, args *daemon.HealthCheckReq, opts ...grpc.CallOption) (*daemon.HealthCheckResp, error)
}

var _ Daemon = (*client.Client)(nil)

// Dumper dumps this node's tasks of the execution in a checkpoint's work, the way its platform
// runs them. A failure it can name the reason of is a Failed error.
type Dumper interface {
	Dump(ctx context.Context, op *apiv1.Operation, work *apiv1.CheckpointWork) ([]Dumped, []*apiv1.Stage, error)
}

// A task's dump, as the daemon answered it.
type Dumped struct {
	Task *apiv1.Task
	Resp *daemon.DumpResp
}

type Helper struct {
	Daemon Daemon
	Node   string
	Dumper Dumper
	// Where the node's runtime leaves its restore reports, as the helper sees it.
	RestoreReports string
	// State is a directory of the helper's own where it keeps what it needs while it can't reach the
	// spoke: its reports, and About. Empty keeps them in memory.
	State string
	// How the helper proves who it is to the spoke: its platform's identity for a node.
	Credentials credentials.PerRPCCredentials
	// GPUs lists the node's GPUs, for its hello; none, without an error, on a node that has none.
	// nil where they are not listed.
	GPUs func(context.Context) ([]*apiv1.Gpu, error)
	// UsersWrite is set where the workloads' own users write the checkpoints, in the filesystem the
	// helper has too. What root can't do in it is then no error, but what they can't is.
	UsersWrite bool

	send           func(*apiv1.NodeMessage) error // of the stream held now, one message at a time; nil between streams
	mu             sync.Mutex                     // guards all below but telling; not held while sending
	telling        sync.Mutex                     // the spoke hears what the node can checkpoint in order; taken before mu
	cancels        map[string]context.CancelCauseFunc
	checkpointable *apiv1.Checkpointable // what the node last said it can checkpoint; nil when its platform does not say
	seq            uint64                // of the last report
	unacked        map[uint64]*unacked
	restoring      map[string]bool // the restore reports sent and not yet acknowledged, by file
	about          *apiv1.About    // what the spoke last told
}

// A report the spoke has not acknowledged yet.
type unacked struct {
	msg   *apiv1.NodeMessage
	until time.Time // past it, the spoke has given up on what it reports
	acked func()    // nil, or what to do once the spoke has it
}

// Run holds the stream to the spoke at address until it breaks or ctx is done. The spoke must
// present a certificate signed by the CA in caPath; the helper sends it its Credentials. What
// the node's daemon can't do is told as its health (tellHealth), and keeps the node from being ready.
func (h *Helper) Run(ctx context.Context, address, caPath string) error {
	roots, err := spokeRoots(caPath)
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewClientTLSFromCert(roots, "")), grpc.WithPerRPCCredentials(h.Credentials),
		// A spoke that went away without closing the stream is noticed within a minute.
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 30 * time.Second, Timeout: 20 * time.Second}))
	if err != nil {
		return err
	}
	defer conn.Close()
	stream, err := propagatorv1grpc.NewNodeAgentClient(conn).Connect(ctx)
	if err != nil {
		return err
	}
	return h.Serve(ctx, stream.Send, stream.Recv)
}

// Reconnecting to the spoke: the wait grows from SPOKE_MIN_BACKOFF to SPOKE_MAX_BACKOFF, and starts
// over once a stream has stayed up SPOKE_HEALTHY_AFTER.
const (
	SPOKE_MIN_BACKOFF   = 1 * time.Second
	SPOKE_MAX_BACKOFF   = 2 * time.Minute
	SPOKE_HEALTHY_AFTER = 5 * time.Minute
)

// Supervise holds the stream to the spoke (Run) until ctx is done, connecting again whenever it
// breaks. Each wait is drawn at random up to the backoff, so that the nodes of a cluster whose
// spoke restarted do not all come back at once.
func (h *Helper) Supervise(ctx context.Context, address, caPath string) {
	backoff := SPOKE_MIN_BACKOFF
	for {
		started := time.Now()
		err := h.Run(ctx, address, caPath)
		if ctx.Err() != nil {
			return
		}
		// The spoke's CA reaches a new node a minute or two after it starts: that wait is not a
		// failing connection, and must not grow the backoff.
		if time.Since(started) >= SPOKE_HEALTHY_AFTER || errors.Is(err, os.ErrNotExist) {
			backoff = SPOKE_MIN_BACKOFF
		}
		// Retries are expected while the spoke restarts; only a connection that has been down
		// long enough to reach the backoff cap is worth alerting on.
		event := log.Warn()
		if backoff == SPOKE_MAX_BACKOFF {
			event = log.Error()
		}
		wait := rand.N(backoff) + 100*time.Millisecond
		event.Err(err).Dur("retry_in", wait).Msg("connection to the spoke stopped, reconnecting")
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		backoff = min(backoff*2, SPOKE_MAX_BACKOFF)
	}
}

// How long the helper keeps in memory a report the spoke has not acknowledged, across streams: about as
// long as the spoke waits for a node before it gives the operation up.
const REPORT_FOR = 10 * time.Minute

// How often a node without GPUs looks again, for a driver that was not loaded yet.
const GPUS_AGAIN = 5 * time.Minute

// Serve says hello, sends again every report the spoke has not acknowledged, and then does the
// work that arrives, until recv fails. It does not wait for work in flight: that goes on, under
// ctx, and reports on the stream held when it ends.
func (h *Helper) Serve(ctx context.Context, send func(*apiv1.NodeMessage) error, recv func() (*apiv1.Work, error)) error {
	hello := h.hello(ctx)
	if err := send(apiv1.NodeMessage_builder{Hello: hello}.Build()); err != nil {
		return err
	}
	log.Info().Str("node", h.Node).Msg("connected to the spoke")
	var sending sync.Mutex // a stream takes one message at a time
	send = func(send func(*apiv1.NodeMessage) error) func(*apiv1.NodeMessage) error {
		return func(msg *apiv1.NodeMessage) error {
			sending.Lock()
			defer sending.Unlock()
			return send(msg)
		}
	}(send)
	h.telling.Lock()
	h.mu.Lock()
	checkpointable := h.checkpointable
	h.mu.Unlock()
	if checkpointable != nil {
		if err := send(apiv1.NodeMessage_builder{Checkpointable: checkpointable}.Build()); err != nil {
			h.telling.Unlock()
			return err
		}
	}
	h.mu.Lock()
	h.send = send
	if h.cancels == nil {
		h.cancels = map[string]context.CancelCauseFunc{}
	}
	again := h.keptReports()
	h.mu.Unlock()
	h.telling.Unlock()
	defer func() {
		h.mu.Lock()
		h.send = nil
		h.mu.Unlock()
	}()
	// A scan belongs to the stream that requested it. Never finish a partial
	// listing on a new stream where an earlier page might have been lost.
	storageCtx, stopStorage := context.WithCancel(ctx)
	defer stopStorage()
	if h.GPUs != nil && len(hello.GetGpus()) == 0 {
		go h.tellGPUs(storageCtx, GPUS_AGAIN)
	}
	for _, msg := range again {
		if err := send(msg); err != nil {
			return err
		}
	}
	for {
		work, err := recv()
		if err != nil {
			return err
		}
		if seq := work.GetAck(); seq != 0 {
			h.acked(seq)
			continue
		}
		if work.HasAbout() { // comes once, first
			h.keepAbout(work.GetAbout())
			go h.tellHealth(storageCtx, HEALTH_AGAIN, len(hello.GetParts()) > 0)
			continue
		}
		id := work.GetOperation().GetId()
		switch {
		case work.GetCancel():
			h.mu.Lock()
			if cancel := h.cancels[id]; cancel != nil {
				cancel(errCancelled)
			}
			h.mu.Unlock()
		case work.HasStorage():
			go h.storage(storageCtx, work.GetStorage(), send)
		case work.HasCheckpoint():
			opCtx, cancel := context.WithCancelCause(ctx)
			h.mu.Lock()
			h.cancels[id] = cancel
			h.mu.Unlock()
			go func() {
				defer cancel(nil)
				h.checkpoint(opCtx, work.GetOperation(), work.GetCheckpoint())
				h.mu.Lock()
				delete(h.cancels, id)
				h.mu.Unlock()
			}()
		}
	}
}

// gpus are the node's GPUs, none when they can't be listed.
func (h *Helper) gpus(ctx context.Context) []*apiv1.Gpu {
	if h.GPUs == nil {
		return nil
	}
	gpus, err := h.GPUs(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("could not list the node's GPUs")
	}
	return gpus
}

// tellGPUs says hello again once the node's GPUs can be listed, for a driver that loads after the
// helper starts: the spoke meters their memory from it.
func (h *Helper) tellGPUs(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if len(h.gpus(ctx)) == 0 {
			continue
		}
		if err := h.sendNow(apiv1.NodeMessage_builder{Hello: h.hello(ctx)}.Build()); err != nil {
			log.Warn().Err(err).Msg("the spoke was not told the node's GPUs; it hears them on the next stream")
		}
		return
	}
}

// How often the spoke is told the node's health; a tenth of it while there are errors, so that a node
// that was mended soon shows as ready.
const HEALTH_AGAIN = 5 * time.Minute

// How often the checkpoint storage is tried along with it, unless it failed: each time writes a file.
const STORAGE_AGAIN = time.Hour

// tellHealth tells the spoke what the daemon's health check finds, of every plugin, until ctx is done.
// known is whether the hello had the node's components, which it lacks when the daemon starts after
// the helper: they are then told with another hello.
func (h *Helper) tellHealth(ctx context.Context, every time.Duration, known bool) {
	var storage []*apiv1.HealthCheck // as last tried
	var tried time.Time
	for {
		dir := h.About().GetCheckpointDir()
		if time.Since(tried) < STORAGE_AGAIN && !slices.ContainsFunc(storage, failed) {
			dir = ""
		}
		health := h.health(ctx, dir)
		if ctx.Err() != nil {
			return
		}
		if dir == "" {
			health.SetChecks(append(health.GetChecks(), storage...))
		} else {
			storage = nil
			for _, c := range health.GetChecks() {
				if c.GetPart() == cedana_io.STORAGE_CHECK { // not there if the daemon did not answer
					storage, tried = append(storage, c), time.Now()
				}
			}
		}
		again := every
		if slices.ContainsFunc(health.GetChecks(), failed) {
			again = every / 10
		}
		messages := []*apiv1.NodeMessage{apiv1.NodeMessage_builder{Health: health}.Build()}
		if !known && !slices.ContainsFunc(health.GetChecks(), func(c *apiv1.HealthCheck) bool { return c.GetPart() == DAEMON_CHECK }) {
			known = true
			messages = append(messages, apiv1.NodeMessage_builder{Hello: h.hello(ctx)}.Build())
		}
		for _, msg := range messages {
			if err := h.sendNow(msg); err != nil {
				log.Warn().Err(err).Msg("the spoke was not told the node's health")
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(again):
		}
	}
}

func failed(c *apiv1.HealthCheck) bool { return len(c.GetErrors()) > 0 }

// DAEMON_CHECK is the part of a health check that says the daemon doesn't answer.
const DAEMON_CHECK = "daemon"

// HEALTH_TIMEOUT is how long a health check may take. A daemon that is down has as long to come up.
var HEALTH_TIMEOUT = client.DEFAULT_HEALTH_TIMEOUT

// health is the daemon's health check, of every plugin and of storage if given, as the spoke's API has it.
func (h *Helper) health(ctx context.Context, storage string) *apiv1.NodeHealth {
	ctx, cancel := context.WithTimeout(ctx, HEALTH_TIMEOUT)
	defer cancel()
	health := apiv1.NodeHealth_builder{CheckedAt: timestamppb.Now()}.Build()
	resp, err := h.Daemon.HealthCheck(ctx, &daemon.HealthCheckReq{Full: true, Storage: storage}, grpc.WaitForReady(true))
	if err != nil {
		// The client colors its errors, for a terminal
		health.SetChecks([]*apiv1.HealthCheck{apiv1.HealthCheck_builder{Part: DAEMON_CHECK, Name: "answer", Errors: []string{text.StripEscape(err.Error())}}.Build()})
	}
	for _, result := range resp.GetResults() {
		for _, c := range result.GetComponents() {
			health.SetChecks(append(health.GetChecks(), apiv1.HealthCheck_builder{
				Part: result.GetName(), Name: c.GetName(), Value: c.GetData(), Errors: c.GetErrors(), Warnings: c.GetWarnings(),
			}.Build()))
		}
	}
	if h.UsersWrite && storage != "" && !strings.Contains(storage, "://") {
		health.SetChecks(usersWrite(storage, health.GetChecks()))
	}
	return health
}

// usersWrite makes the checks of a directory that root writes into those of one that users write.
func usersWrite(dir string, checks []*apiv1.HealthCheck) []*apiv1.HealthCheck {
	info, err := os.Stat(dir)
	if err != nil {
		return checks // the daemon's check says so
	}
	for _, c := range checks {
		if c.GetPart() == cedana_io.STORAGE_CHECK && c.GetName() == "write" && failed(c) {
			c.SetWarnings(append(c.GetWarnings(), "root can't use it, so Cedana can't delete checkpoints here: "+c.GetErrors()[0]))
			c.SetErrors(nil)
		}
	}
	if info.Mode()&0o022 == 0 {
		checks = append(checks, apiv1.HealthCheck_builder{Part: cedana_io.STORAGE_CHECK, Name: "users", Value: info.Mode().String(), Errors: []string{
			"jobs are checkpointed as their own users, who can't write in " + dir + ": chmod 1777 it"}}.Build())
	}
	return checks
}

// hello is what the node says of itself to the spoke.
func (h *Helper) hello(ctx context.Context) *apiv1.NodeHello {
	return apiv1.NodeHello_builder{
		Node: h.Node, Versions: map[string]string{"cedana": version.Version}, Parts: h.parts(ctx), RestoreReports: true,
		Gpus: h.gpus(ctx),
	}.Build()
}

// SetCheckpointable tells the spoke which workloads on this node it can checkpoint, where the node
// is what knows, each with the checkpoint name it was submitted with, if any. It is told again on
// each new stream.
func (h *Helper) SetCheckpointable(names map[string]string) {
	c := apiv1.Checkpointable_builder{WorkloadIds: slices.Sorted(maps.Keys(names)), CheckpointNames: map[string]string{}}.Build()
	for id, name := range names {
		if name != "" {
			c.GetCheckpointNames()[id] = name
		}
	}
	h.telling.Lock()
	defer h.telling.Unlock()
	h.mu.Lock()
	if proto.Equal(h.checkpointable, c) {
		h.mu.Unlock()
		return
	}
	h.checkpointable = c
	h.mu.Unlock()
	if err := h.sendNow(apiv1.NodeMessage_builder{Checkpointable: c}.Build()); err != nil && err != errNotConnected {
		log.Warn().Err(err).Msg("could not tell the spoke what this node can checkpoint; it is told on the next stream")
	}
}

// RESTORE_REPORTS_KEPT is how long a restore's report waits for a stream to the spoke: past it,
// the spoke has given the restore up.
const RESTORE_REPORTS_KEPT = 24 * time.Hour

// Restores sends the spoke what this node's runtime reported of each restore it ran
// (restorereport), and removes each report once the spoke has it, until ctx is done. Reports wait
// while there is no stream.
func (h *Helper) Restores(ctx context.Context) {
	for {
		files, _ := restorereport.Pending(h.RestoreReports)
		for _, f := range files {
			r, err := restorereport.Read(f)
			if err != nil {
				log.Warn().Err(err).Str("file", f).Msg("a restore report could not be read; removed")
				os.Remove(f)
				continue
			}
			h.mu.Lock()
			sent := h.restoring[f]
			h.mu.Unlock()
			keep := RESTORE_REPORTS_KEPT
			if r.Started != "" { // the spoke waits for none, but wants to know
				keep = KEPT_REPORTS_FOR
			}
			if time.Since(r.StartedAt) > keep {
				log.Warn().Str("operation_id", r.Operation).Msg("a restore report never reached the spoke; removed")
				h.restored(f)
				continue
			}
			if sent {
				continue
			}
			h.mu.Lock()
			if h.restoring == nil {
				h.restoring = map[string]bool{}
			}
			h.restoring[f] = true
			h.mu.Unlock()
			logRestore(r)
			h.deliver(apiv1.NodeMessage_builder{Operation: restoreOperation(r)}.Build(), r.StartedAt.Add(keep), func() {
				log.Info().Str("operation_id", r.Operation).Str("task", r.Task).Str("outcome", r.Outcome).Msg("restore reported")
				h.restored(f)
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// logRestore logs a report as what ran the restore, which sends no telemetry of its own.
func logRestore(r restorereport.Report) {
	if r.Service == "" { // the daemon, which logged it itself
		return
	}
	event, what := log.Info(), "restored"
	switch r.Outcome {
	case restorereport.Restored:
	case restorereport.StartedFresh:
		event, what = log.Warn(), "restore failed, started fresh"
	default:
		event, what = log.Error(), "restore failed"
	}
	if r.Error != "" {
		event = event.Str("error", r.Error)
	}
	event.Str(logging.SERVICE_FIELD, r.Service).Str("operation_id", r.Operation).Str("task", r.Task).
		Msgf("%s in %s", what, time.Duration(r.DurationMs)*time.Millisecond)
}

// restoreOperation is a runtime's report as the spoke takes it: one container of a restore.
func restoreOperation(r restorereport.Report) *apiv1.Operation {
	stages := StagesOf(r.Operation, r.Profile, r.Task, r.StartedAt)
	if stages == nil { // no profile: the whole restore is the one stage
		stages = []*apiv1.Stage{apiv1.Stage_builder{
			Name: "restore", TaskId: r.Task, StartedAt: timestamppb.New(r.StartedAt),
			Duration: durationpb.New(time.Duration(r.DurationMs) * time.Millisecond), Bytes: r.Bytes,
		}.Build()}
	}
	// A restore that failed says so in a stage: the step that did, else where it got to.
	if r.Error != "" && !slices.ContainsFunc(stages, func(s *apiv1.Stage) bool { return s.GetError() != "" }) {
		stages[len(stages)-1].SetError(r.Error)
	}
	op := &apiv1.Operation{}
	if r.Started != "" { // by this node, so the spoke has not heard of it
		if err := protojson.Unmarshal([]byte(r.Started), op); err != nil {
			log.Error().Err(err).Str("operation_id", r.Operation).Msg("what this node started can't be read")
		}
		op.SetFinishedAt(timestamppb.New(r.StartedAt.Add(time.Duration(r.DurationMs) * time.Millisecond)))
	}
	op.SetId(r.Operation)
	op.SetKind(apiv1.OperationKind_OPERATION_KIND_RESTORE)
	op.SetState(apiv1.OperationState_OPERATION_STATE_SUCCEEDED)
	op.SetStages(stages)
	container := r.Task[strings.LastIndex(r.Task, "/")+1:]
	switch r.Outcome {
	case restorereport.Restored:
	case restorereport.StartedFresh:
		op.SetState(apiv1.OperationState_OPERATION_STATE_FAILED)
		op.SetFailureReason(apiv1.FailureReason_FAILURE_REASON_STARTED_FRESH)
		op.SetMessage(fmt.Sprintf("%s: the restore failed, so it started fresh: %s", container, r.Error))
	default:
		op.SetState(apiv1.OperationState_OPERATION_STATE_FAILED)
		op.SetMessage(fmt.Sprintf("%s: the restore failed: %s", container, r.Error))
	}
	return op
}

// parts are the components on this node, from the daemon's health check. Without them the node
// still works: the spoke just cannot show them.
func (h *Helper) parts(ctx context.Context) map[string]*apiv1.Part {
	resp, err := h.Daemon.HealthCheck(ctx, &daemon.HealthCheckReq{})
	if err != nil {
		log.Warn().Err(err).Msg("this node's components could not be read from the daemon")
		return nil
	}
	return partsOf(resp.GetParts())
}

// partsOf is the daemon's parts as the spoke's API has them.
func partsOf(parts map[string]*daemon.Part) map[string]*apiv1.Part {
	out := map[string]*apiv1.Part{}
	for name, p := range parts {
		facts := map[string]*apiv1.Fact{}
		for fact, value := range p.GetFacts() {
			facts[fact] = apiv1.Fact_builder{Values: value.GetValues()}.Build()
		}
		out[name] = apiv1.Part_builder{Format: p.GetFormat(), Version: p.GetVersion(), Facts: facts}.Build()
	}
	return out
}

// A failure with the reason the spoke shows for it.
type failure struct {
	reason apiv1.FailureReason
	err    error
}

func (f *failure) Error() string { return f.err.Error() }

// Failed is a failure for the reason the spoke shows for it.
func Failed(reason apiv1.FailureReason, format string, a ...any) error {
	return &failure{reason, fmt.Errorf(format, a...)}
}

// errCancelled is why a checkpoint's context ends when the spoke cancels its operation, as
// against the stream it came on breaking.
var errCancelled = errors.New("cancelled")

// checkpoint dumps this node's tasks of the execution and reports the outcome.
func (h *Helper) checkpoint(ctx context.Context, op *apiv1.Operation, work *apiv1.CheckpointWork) {
	dumps, stages, err := h.Dumper.Dump(ctx, op, work)
	h.finish(ctx, op, work, dumps, stages, err)
}

// finish reports the outcome of a checkpoint: the checkpoint as this node left it, when it wrote
// any of it, then the operation's end with the stages and storage metrics of each dump.
func (h *Helper) finish(ctx context.Context, op *apiv1.Operation, work *apiv1.CheckpointWork, dumps []Dumped, stages []*apiv1.Stage, err error) {
	id := op.GetId()
	log := log.With().Str("operation_id", id).Str("checkpoint_id", work.GetCheckpointId()).Logger()
	// SECURITY: the workload's own user may be the one who says where a dump is, and root deletes what is there
	// when they delete the checkpoint. It is named after the checkpoint, so it can't be another's.
	for _, d := range dumps {
		if paths := d.Resp.GetPaths(); len(paths) == 0 || !names(path.Base(manifest.Path(paths[0])), work.GetCheckpointId()) {
			dumps, err = nil, errors.Join(err, fmt.Errorf("the dump of %s is not where checkpoint %s goes: %q", d.Task.GetName(), work.GetCheckpointId(), paths))
			break
		}
	}
	report := proto.CloneOf(op)
	report.SetCheckpointId(work.GetCheckpointId())
	report.SetStages(stages)
	report.SetStorageMetrics(storageMetrics(dumps))
	report.SetFinishedAt(timestamppb.Now())
	switch {
	case err == nil:
		report.SetState(apiv1.OperationState_OPERATION_STATE_SUCCEEDED)
		log.Info().Int("tasks", len(dumps)).Msg("checkpoint written")
	case errors.Is(context.Cause(ctx), errCancelled):
		// Asked for, so not a failure: ended like a cancelled restore, with no reason or message.
		report.SetState(apiv1.OperationState_OPERATION_STATE_CANCELLED)
		log.Info().Msg("checkpoint cancelled")
	default:
		report.SetState(apiv1.OperationState_OPERATION_STATE_FAILED)
		report.SetFailureReason(apiv1.FailureReason_FAILURE_REASON_INTERNAL)
		if f := (*failure)(nil); errors.As(err, &f) {
			report.SetFailureReason(f.reason)
		}
		report.SetMessage(text.StripEscape(err.Error()))
		log.Error().Err(err).Msg("checkpoint failed")
	}
	if c := h.written(ctx, op, work, dumps, err != nil); c != nil {
		h.report(apiv1.NodeMessage_builder{Checkpoint: c}.Build())
	}
	h.report(apiv1.NodeMessage_builder{Operation: report}.Build())
}

// Labels are what a task's dump keeps in its manifest: once the workload is gone, they say where
// it came from.
func Labels(op *apiv1.Operation, work *apiv1.CheckpointWork, task *apiv1.Task, node string) map[string]string {
	source, _ := protojson.Marshal(work.GetWorkload()) // a message always marshals
	labels := map[string]string{
		manifest.LabelCheckpoint:     work.GetCheckpointId(),
		manifest.LabelCheckpointName: work.GetCheckpointName(),
		manifest.LabelOperation:      op.GetId(),
		manifest.LabelPolicy:         op.GetPolicy(),
		manifest.LabelNode:           node,
		manifest.LabelTask:           task.GetId(),
		manifest.LabelTaskName:       task.GetName(),
		manifest.LabelWorkload:       string(source),
		manifest.LabelSpec:           string(work.GetSpec()),
	}
	if len(work.GetLabels()) > 0 {
		asked, _ := json.Marshal(work.GetLabels()) // a map of strings always marshals
		labels[manifest.LabelLabels] = string(asked)
	}
	return labels
}

// written is the checkpoint as this node left it; nil when it wrote none of it. A dump with a
// manifest is what storage holds. One without is still being stored, or failed when the checkpoint
// did: its manifest is written last, once its data is stored, so the next scan of storage finds
// what became of it.
func (h *Helper) written(ctx context.Context, op *apiv1.Operation, work *apiv1.CheckpointWork, dumps []Dumped, broke bool) *apiv1.Checkpoint {
	if len(dumps) == 0 {
		return nil
	}
	var manifests []*daemon.Manifest
	var unfinished []Dumped
	for _, d := range dumps {
		m, err := h.manifest(ctx, manifest.Path(d.Resp.GetPaths()[0]))
		if err != nil {
			log.Debug().Err(err).Str("path", d.Resp.GetPaths()[0]).Msg("no manifest yet")
			unfinished = append(unfinished, d)
			continue
		}
		// SECURITY: what it is of is what this node was asked for, not what the manifest says: a dump taken as
		// the workload's own user is theirs to write in.
		m.Labels = Labels(op, work, d.Task, h.Node)
		m.Path = d.Resp.GetPaths()[0]
		manifests = append(manifests, m)
	}
	var c *apiv1.Checkpoint
	if checkpoints := checkpointsOf(h.Node, manifests); len(checkpoints) == 1 {
		c = checkpoints[0]
	} else {
		w := work.GetWorkload()
		source := apiv1.CheckpointSource_builder{ClusterId: w.GetClusterId(), Workload: w, Spec: work.GetSpec()}.Build()
		if len(w.GetExecutions()) == 1 {
			source.SetExecutionId(w.GetExecutions()[0].GetId())
		}
		c = apiv1.Checkpoint_builder{
			Id: work.GetCheckpointId(), Name: work.GetCheckpointName(), OperationId: op.GetId(), Policy: op.GetPolicy(),
			CreatedAt: timestamppb.Now(), Source: source, Labels: work.GetLabels(),
		}.Build()
	}
	state := apiv1.StorageState_STORAGE_STATE_WRITING
	if broke {
		state = apiv1.StorageState_STORAGE_STATE_FAILED
	}
	for _, d := range unfinished {
		c.SetTasks(append(c.GetTasks(), apiv1.TaskCheckpoint_builder{
			TaskId: d.Task.GetId(), TaskName: d.Task.GetName(), Node: h.Node, Path: d.Resp.GetPaths()[0],
			StorageState: state, StorageTier: tierOf(d.Resp.GetStorageTier()),
		}.Build()))
	}
	switch {
	case broke:
		c.SetState(apiv1.CheckpointState_CHECKPOINT_STATE_FAILED)
	case len(unfinished) > 0:
		c.SetState(apiv1.CheckpointState_CHECKPOINT_STATE_WRITING)
	}
	return c
}

// storageMetrics are what storage reported of each dump.
func storageMetrics(dumps []Dumped) (metrics []*apiv1.StorageMetric) {
	for _, d := range dumps {
		reported := d.Resp.GetStorageMetrics()
		for _, name := range slices.Sorted(maps.Keys(reported)) {
			metrics = append(metrics, apiv1.StorageMetric_builder{Name: name, TaskId: d.Task.GetId(), Value: reported[name]}.Build())
		}
	}
	return metrics
}

// restored forgets the restore report in file f: the spoke has it, or has given the restore up.
func (h *Helper) restored(f string) {
	os.Remove(f)
	h.mu.Lock()
	delete(h.restoring, f)
	h.mu.Unlock()
}

// report delivers an operation or checkpoint report: an end the spoke never hears leaves the
// operation open until its deadline.
func (h *Helper) report(msg *apiv1.NodeMessage) {
	if forget := h.keepReport(msg); forget != nil {
		h.deliver(msg, time.Now().Add(KEPT_REPORTS_FOR), forget)
		return
	}
	h.deliver(msg, time.Now().Add(REPORT_FOR), nil)
}

// deliver sends msg on the stream held now, if there is one, and keeps it until the spoke
// acknowledges it (then calls acked, if not nil) or until, past which the spoke has given up on
// it. Serve sends it again on each new stream: a message sent on a stream that broke may never
// have reached the spoke.
func (h *Helper) deliver(msg *apiv1.NodeMessage, until time.Time, acked func()) {
	h.mu.Lock()
	h.seq++
	msg.SetSeq(h.seq)
	if h.unacked == nil {
		h.unacked = map[uint64]*unacked{}
	}
	h.unacked[h.seq] = &unacked{msg: msg, until: until, acked: acked}
	send := h.send
	h.mu.Unlock()
	if send != nil {
		if err := send(msg); err != nil {
			log.Debug().Err(err).Uint64("seq", msg.GetSeq()).Msg("report not sent; it is sent again on the next stream")
		}
	}
}

// keptReports are the reports the spoke has not acknowledged, oldest first, to send on a new
// stream. Those it has given up on are dropped. Called with mu held.
func (h *Helper) keptReports() []*apiv1.NodeMessage {
	now := time.Now()
	seqs := slices.Sorted(maps.Keys(h.unacked))
	msgs := make([]*apiv1.NodeMessage, 0, len(seqs))
	for _, seq := range seqs {
		u := h.unacked[seq]
		if now.After(u.until) {
			log.Error().Str("operation_id", u.msg.GetOperation().GetId()).Str("checkpoint_id", u.msg.GetCheckpoint().GetId()).Msg("a report never reached the spoke; dropped")
			delete(h.unacked, seq)
			if u.acked != nil {
				go u.acked() // it may take mu
			}
			continue
		}
		msgs = append(msgs, u.msg)
	}
	return msgs
}

// acked forgets the report with seq: the spoke has it.
func (h *Helper) acked(seq uint64) {
	h.mu.Lock()
	u := h.unacked[seq]
	delete(h.unacked, seq)
	h.mu.Unlock()
	if u != nil && u.acked != nil {
		u.acked()
	}
}

// sendNow sends msg on the stream held now, if there is one.
func (h *Helper) sendNow(msg *apiv1.NodeMessage) error {
	h.mu.Lock()
	send := h.send
	h.mu.Unlock()
	if send == nil {
		return errNotConnected
	}
	return send(msg)
}

var errNotConnected = errors.New("not connected to the spoke")

// StagesOf is the profile of a task's dump or restore as stages of the operation: its steps, the first
// from when the node took the operation up (started). A profile whose process had nowhere to send
// the operation's trace and log to has them sent from here.
func StagesOf(operation string, data *profiling.Data, taskID string, started time.Time) (stages []*apiv1.Stage) {
	if data == nil || len(data.Steps) == 0 {
		return nil
	}
	if !data.Exported {
		of := []attribute.KeyValue{attribute.String(metrics.OPERATION_ATTRIBUTE, operation), attribute.String(metrics.TASK_ATTRIBUTE, taskID)}
		profiling.Export(metrics.WithLogger(context.Background(), of...), "cedana", data, of...)
	}
	for i, step := range data.Steps {
		took := time.Duration(step.Duration)
		if i == 0 && step.Name == profiling.STEP_PREPARE && started.Before(step.Start) {
			took += step.Start.Sub(started)
			step.Start = started
		}
		stages = append(stages, apiv1.Stage_builder{
			Name: step.Name, TaskId: taskID, StartedAt: timestamppb.New(step.Start), Duration: durationpb.New(took),
			Bytes: step.IO, Error: step.Error,
		}.Build())
	}
	return stages
}

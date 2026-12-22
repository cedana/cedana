// Package nodeagent is a node's side of the stream to its cluster's spoke: it takes the checkpoint
// work the spoke sends, has its platform's Dumper dump the tasks on this node, and reports how it
// went. It also does the spoke's work in checkpoint storage, sends the restores the node's runtime
// reports, and serves the door through which the node reaches the spoke. Kubernetes' helper,
// SLURM's agent and a single machine's agent (cedana machine agent) are its platforms.
package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"buf.build/gen/go/cedana/cedana/grpc/go/propagator/v1/propagatorv1grpc"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
	"github.com/cedana/cedana/pkg/client"
	"github.com/cedana/cedana/pkg/logging"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/cedana/cedana/pkg/metrics"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/restorereport"
	"github.com/cedana/cedana/pkg/version"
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

type Agent struct {
	Daemon Daemon
	Node   string
	Dumper Dumper
	// Where the node's runtime leaves its restore reports, as the agent sees it.
	RestoreReports string
	// How the agent proves who it is to the spoke: its platform's identity for a node.
	Credentials credentials.PerRPCCredentials
	// Upgrade installs a release the spoke gives the node; nil on a platform whose nodes upgrade
	// only with their install. Release is the picked release the node runs, empty for its
	// install's own.
	Upgrade func(ctx context.Context, work *apiv1.ReleaseWork) error
	Release func() string

	listGPUs       func(context.Context) ([]*apiv1.Gpu, error) // nvidiaGPUs when nil
	send           func(*apiv1.NodeMessage) error              // of the stream held now, one message at a time; nil between streams
	mu             sync.Mutex                                  // guards all below but telling; not held while sending
	telling        sync.Mutex                                  // the spoke hears what the node can checkpoint in order; taken before mu
	cancels        map[string]context.CancelCauseFunc
	checkpointable []string // what the node last said it can checkpoint; nil when its platform does not say
	seq            uint64   // of the last report
	unacked        map[uint64]*unacked
	restoring      map[string]bool // the restore reports sent and not yet acknowledged, by file
	upgrading      bool            // a release is being installed
}

// A report the spoke has not acknowledged yet.
type unacked struct {
	msg   *apiv1.NodeMessage
	until time.Time // past it, the spoke has given up on what it reports
	acked func()    // nil, or what to do once the spoke has it
}

// Run holds the stream to the spoke at address until it breaks or ctx is done. The spoke must
// present a certificate signed by the CA in caPath; the agent sends it its Credentials.
func (a *Agent) Run(ctx context.Context, address, caPath string) error {
	roots, err := spokeRoots(caPath)
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewClientTLSFromCert(roots, "")), grpc.WithPerRPCCredentials(a.Credentials),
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
	return a.Serve(ctx, stream.Send, stream.Recv)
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
func (a *Agent) Supervise(ctx context.Context, address, caPath string) {
	backoff := SPOKE_MIN_BACKOFF
	for {
		started := time.Now()
		err := a.Run(ctx, address, caPath)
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

// How long the agent keeps a report the spoke has not acknowledged, across streams: about as long
// as the spoke waits for a node before it gives the operation up.
const REPORT_FOR = 10 * time.Minute

// How often a node without GPUs looks again, for a driver that was not loaded yet.
const GPUS_AGAIN = 5 * time.Minute

// Serve says hello, sends again every report the spoke has not acknowledged, and then does the
// work that arrives, until recv fails. It does not wait for work in flight: that goes on, under
// ctx, and reports on the stream held when it ends.
func (a *Agent) Serve(ctx context.Context, send func(*apiv1.NodeMessage) error, recv func() (*apiv1.Work, error)) error {
	hello := a.hello(ctx)
	if err := send(apiv1.NodeMessage_builder{Hello: hello}.Build()); err != nil {
		return err
	}
	log.Info().Str("node", a.Node).Msg("connected to the spoke")
	var sending sync.Mutex // a stream takes one message at a time
	send = func(send func(*apiv1.NodeMessage) error) func(*apiv1.NodeMessage) error {
		return func(msg *apiv1.NodeMessage) error {
			sending.Lock()
			defer sending.Unlock()
			return send(msg)
		}
	}(send)
	a.telling.Lock()
	a.mu.Lock()
	checkpointable := a.checkpointable
	a.mu.Unlock()
	if checkpointable != nil {
		if err := send(apiv1.NodeMessage_builder{Checkpointable: apiv1.Checkpointable_builder{WorkloadIds: checkpointable}.Build()}.Build()); err != nil {
			a.telling.Unlock()
			return err
		}
	}
	a.mu.Lock()
	a.send = send
	if a.cancels == nil {
		a.cancels = map[string]context.CancelCauseFunc{}
	}
	again := a.keptReports()
	a.mu.Unlock()
	a.telling.Unlock()
	defer func() {
		a.mu.Lock()
		a.send = nil
		a.mu.Unlock()
	}()
	// A scan belongs to the stream that requested it. Never finish a partial
	// listing on a new stream where an earlier page might have been lost.
	storageCtx, stopStorage := context.WithCancel(ctx)
	defer stopStorage()
	if len(hello.GetGpus()) == 0 {
		go a.tellGPUs(storageCtx, GPUS_AGAIN)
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
			a.acked(seq)
			continue
		}
		id := work.GetOperation().GetId()
		switch {
		case work.GetCancel():
			a.mu.Lock()
			if cancel := a.cancels[id]; cancel != nil {
				cancel(errCancelled)
			}
			a.mu.Unlock()
		case work.HasStorage():
			go a.storage(storageCtx, work.GetStorage(), send)
		case work.HasRelease() && a.Upgrade != nil:
			a.mu.Lock()
			busy := a.upgrading
			a.upgrading = true
			a.mu.Unlock()
			if !busy {
				go a.upgrade(ctx, work.GetRelease())
			}
		case work.HasCheckpoint():
			opCtx, cancel := context.WithCancelCause(ctx)
			a.mu.Lock()
			a.cancels[id] = cancel
			a.mu.Unlock()
			go func() {
				defer cancel(nil)
				a.checkpoint(opCtx, work.GetOperation(), work.GetCheckpoint())
				a.mu.Lock()
				delete(a.cancels, id)
				a.mu.Unlock()
			}()
		}
	}
}

// gpus are the node's NVIDIA GPUs, none when its driver doesn't answer.
func (a *Agent) gpus(ctx context.Context) []*apiv1.Gpu {
	list := a.listGPUs
	if list == nil {
		list = nvidiaGPUs
	}
	gpus, err := list(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("could not list the node's GPUs")
	}
	return gpus
}

// tellGPUs says hello again once the node's GPUs can be listed, for a driver that loads after the
// agent starts: the spoke meters their memory from it.
func (a *Agent) tellGPUs(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if len(a.gpus(ctx)) == 0 {
			continue
		}
		if err := a.sendNow(apiv1.NodeMessage_builder{Hello: a.hello(ctx)}.Build()); err != nil {
			log.Warn().Err(err).Msg("the spoke was not told the node's GPUs; it hears them on the next stream")
		}
		return
	}
}

// nvidiaGPUs lists the GPUs nvidia-smi shows; none on a node without it.
func nvidiaGPUs(ctx context.Context) ([]*apiv1.Gpu, error) {
	if _, err := exec.LookPath("nvidia-smi"); err != nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=name,memory.total,uuid", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil, fmt.Errorf("nvidia-smi: %w", err)
	}
	return parseGPUs(string(out)), nil
}

// parseGPUs reads nvidia-smi's "name, MiB, uuid" lines. One without a memory size is left out: the
// spoke then counts the node as unmetered instead of metering it as nothing.
func parseGPUs(out string) (gpus []*apiv1.Gpu) {
	for line := range strings.Lines(out) {
		f := strings.Split(line, ",")
		if len(f) != 3 {
			continue
		}
		mib, err := strconv.ParseInt(strings.TrimSpace(f[1]), 10, 64)
		if err != nil || mib <= 0 {
			continue
		}
		gpus = append(gpus, apiv1.Gpu_builder{Model: strings.TrimSpace(f[0]), MemoryBytes: mib << 20, Uuid: strings.TrimSpace(f[2])}.Build())
	}
	return gpus
}

// hello is what the node says of itself to the spoke.
func (a *Agent) hello(ctx context.Context) *apiv1.NodeHello {
	h := apiv1.NodeHello_builder{
		Node: a.Node, Versions: map[string]string{"cedana": version.Version}, Parts: a.parts(ctx), RestoreReports: true,
		Upgrades: a.Upgrade != nil, Gpus: a.gpus(ctx),
	}.Build()
	if a.Release != nil {
		h.SetRelease(a.Release())
	}
	return h
}

// upgrade installs a release the spoke gave, says how it went, and once it worked, says hello
// again with what the node runs now.
func (a *Agent) upgrade(ctx context.Context, work *apiv1.ReleaseWork) {
	defer func() {
		a.mu.Lock()
		a.upgrading = false
		a.mu.Unlock()
	}()
	log.Info().Str("release", work.GetVersion()).Msg("installing the release the spoke gave")
	result := apiv1.ReleaseResult_builder{Version: work.GetVersion()}.Build()
	if err := a.Upgrade(ctx, work); err != nil {
		log.Error().Err(err).Str("release", work.GetVersion()).Msg("the release was not installed")
		result.SetError(err.Error())
	} else {
		log.Info().Str("release", work.GetVersion()).Msg("release installed")
	}
	if err := a.sendNow(apiv1.NodeMessage_builder{Release: result}.Build()); err != nil {
		log.Warn().Err(err).Msg("the spoke was not told how the release install went")
	}
	if result.GetError() == "" {
		if err := a.sendNow(apiv1.NodeMessage_builder{Hello: a.hello(ctx)}.Build()); err != nil {
			log.Warn().Err(err).Msg("the spoke was not told the release the node runs; it hears it on the next stream")
		}
	}
}

// SetCheckpointable tells the spoke which workloads on this node it can checkpoint, where the node
// is what knows (on SLURM, the jobs submitted with --cedana). It is told again on each new stream.
func (a *Agent) SetCheckpointable(workloadIDs []string) {
	slices.Sort(workloadIDs)
	a.telling.Lock()
	defer a.telling.Unlock()
	a.mu.Lock()
	if a.checkpointable != nil && slices.Equal(a.checkpointable, workloadIDs) {
		a.mu.Unlock()
		return
	}
	a.checkpointable = append([]string{}, workloadIDs...)
	ids := a.checkpointable
	a.mu.Unlock()
	if err := a.sendNow(apiv1.NodeMessage_builder{Checkpointable: apiv1.Checkpointable_builder{WorkloadIds: ids}.Build()}.Build()); err != nil && err != errNotConnected {
		log.Warn().Err(err).Msg("could not tell the spoke what this node can checkpoint; it is told on the next stream")
	}
}

// RESTORE_REPORTS_KEPT is how long a restore's report waits for a stream to the spoke: past it,
// the spoke has given the restore up.
const RESTORE_REPORTS_KEPT = 24 * time.Hour

// Restores sends the spoke what this node's runtime reported of each restore it ran
// (restorereport), and removes each report once the spoke has it, until ctx is done. Reports wait
// while there is no stream.
func (a *Agent) Restores(ctx context.Context) {
	for {
		files, _ := restorereport.Pending(a.RestoreReports)
		for _, f := range files {
			r, err := restorereport.Read(f)
			if err != nil {
				log.Warn().Err(err).Str("file", f).Msg("a restore report could not be read; removed")
				os.Remove(f)
				continue
			}
			a.mu.Lock()
			sent := a.restoring[f]
			a.mu.Unlock()
			if time.Since(r.StartedAt) > RESTORE_REPORTS_KEPT {
				log.Warn().Str("operation_id", r.Operation).Msg("a restore report never reached the spoke; removed")
				a.restored(f)
				continue
			}
			if sent {
				continue
			}
			a.mu.Lock()
			if a.restoring == nil {
				a.restoring = map[string]bool{}
			}
			a.restoring[f] = true
			a.mu.Unlock()
			logRestore(r)
			a.deliver(apiv1.NodeMessage_builder{Operation: restoreOperation(r)}.Build(), r.StartedAt.Add(RESTORE_REPORTS_KEPT), func() {
				log.Info().Str("operation_id", r.Operation).Str("task", r.Task).Str("outcome", r.Outcome).Msg("restore reported")
				a.restored(f)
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
	event.Str(logging.SERVICE_FIELD, r.Service).Str("operation_id", r.Operation).Str("task", r.Task).Str("error", r.Error).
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
	op := apiv1.Operation_builder{
		Id: r.Operation, Kind: apiv1.OperationKind_OPERATION_KIND_RESTORE, State: apiv1.OperationState_OPERATION_STATE_SUCCEEDED,
		Stages: stages,
	}.Build()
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
func (a *Agent) parts(ctx context.Context) map[string]*apiv1.Part {
	resp, err := a.Daemon.HealthCheck(ctx, &daemon.HealthCheckReq{})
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
func (a *Agent) checkpoint(ctx context.Context, op *apiv1.Operation, work *apiv1.CheckpointWork) {
	dumps, stages, err := a.Dumper.Dump(ctx, op, work)
	a.finish(ctx, op, work, dumps, stages, err)
}

// finish reports the outcome of a checkpoint: the checkpoint as this node left it, when it wrote
// any of it, then the operation's end with the stages and storage metrics of each dump.
func (a *Agent) finish(ctx context.Context, op *apiv1.Operation, work *apiv1.CheckpointWork, dumps []Dumped, stages []*apiv1.Stage, err error) {
	id := op.GetId()
	log := log.With().Str("operation_id", id).Str("checkpoint_id", work.GetCheckpointId()).Logger()
	report := proto.CloneOf(op)
	report.SetCheckpointId(work.GetCheckpointId())
	report.SetStages(stages)
	report.SetStorageMetrics(storageMetrics(dumps))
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
		report.SetMessage(err.Error())
		log.Error().Err(err).Msg("checkpoint failed")
	}
	if c := a.written(ctx, op, work, dumps, err != nil); c != nil {
		a.report(apiv1.NodeMessage_builder{Checkpoint: c}.Build())
	}
	a.report(apiv1.NodeMessage_builder{Operation: report}.Build())
}

// Labels are what a task's dump keeps in its manifest: once the workload is gone, they say where
// it came from.
func Labels(op *apiv1.Operation, work *apiv1.CheckpointWork, task *apiv1.Task, node string) map[string]string {
	source, _ := protojson.Marshal(work.GetWorkload()) // a message always marshals
	return map[string]string{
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
}

// written is the checkpoint as this node left it; nil when it wrote none of it. A dump with a
// manifest is what storage holds. One without is still being stored, or failed when the checkpoint
// did: its manifest is written last, once its data is stored, so the next scan of storage finds
// what became of it.
func (a *Agent) written(ctx context.Context, op *apiv1.Operation, work *apiv1.CheckpointWork, dumps []Dumped, broke bool) *apiv1.Checkpoint {
	if len(dumps) == 0 {
		return nil
	}
	var manifests []*daemon.Manifest
	var unfinished []Dumped
	for _, d := range dumps {
		m, err := a.manifest(ctx, manifest.Path(d.Resp.GetPaths()[0]))
		if err != nil {
			log.Debug().Err(err).Str("path", d.Resp.GetPaths()[0]).Msg("no manifest yet")
			unfinished = append(unfinished, d)
			continue
		}
		manifests = append(manifests, m)
	}
	var c *apiv1.Checkpoint
	if checkpoints := checkpointsOf(a.Node, manifests); len(checkpoints) == 1 {
		c = checkpoints[0]
	} else {
		w := work.GetWorkload()
		source := apiv1.CheckpointSource_builder{ClusterId: w.GetClusterId(), Workload: w, Spec: work.GetSpec()}.Build()
		if len(w.GetExecutions()) == 1 {
			source.SetExecutionId(w.GetExecutions()[0].GetId())
		}
		c = apiv1.Checkpoint_builder{
			Id: work.GetCheckpointId(), Name: work.GetCheckpointName(), OperationId: op.GetId(), Policy: op.GetPolicy(),
			CreatedAt: timestamppb.Now(), Source: source,
		}.Build()
	}
	state := apiv1.StorageState_STORAGE_STATE_WRITING
	if broke {
		state = apiv1.StorageState_STORAGE_STATE_FAILED
	}
	for _, d := range unfinished {
		c.SetTasks(append(c.GetTasks(), apiv1.TaskCheckpoint_builder{
			TaskId: d.Task.GetId(), TaskName: d.Task.GetName(), Node: a.Node, Path: d.Resp.GetPaths()[0],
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
func (a *Agent) restored(f string) {
	os.Remove(f)
	a.mu.Lock()
	delete(a.restoring, f)
	a.mu.Unlock()
}

// report delivers an operation or checkpoint report: an end the spoke never hears leaves the
// operation open until its deadline.
func (a *Agent) report(msg *apiv1.NodeMessage) {
	a.deliver(msg, time.Now().Add(REPORT_FOR), nil)
}

// deliver sends msg on the stream held now, if there is one, and keeps it until the spoke
// acknowledges it (then calls acked, if not nil) or until, past which the spoke has given up on
// it. Serve sends it again on each new stream: a message sent on a stream that broke may never
// have reached the spoke.
func (a *Agent) deliver(msg *apiv1.NodeMessage, until time.Time, acked func()) {
	a.mu.Lock()
	a.seq++
	msg.SetSeq(a.seq)
	if a.unacked == nil {
		a.unacked = map[uint64]*unacked{}
	}
	a.unacked[a.seq] = &unacked{msg: msg, until: until, acked: acked}
	send := a.send
	a.mu.Unlock()
	if send != nil {
		if err := send(msg); err != nil {
			log.Debug().Err(err).Uint64("seq", msg.GetSeq()).Msg("report not sent; it is sent again on the next stream")
		}
	}
}

// keptReports are the reports the spoke has not acknowledged, oldest first, to send on a new
// stream. Those it has given up on are dropped. Called with mu held.
func (a *Agent) keptReports() []*apiv1.NodeMessage {
	now := time.Now()
	seqs := slices.Sorted(maps.Keys(a.unacked))
	msgs := make([]*apiv1.NodeMessage, 0, len(seqs))
	for _, seq := range seqs {
		u := a.unacked[seq]
		if now.After(u.until) {
			log.Error().Str("operation_id", u.msg.GetOperation().GetId()).Str("checkpoint_id", u.msg.GetCheckpoint().GetId()).Msg("a report never reached the spoke; dropped")
			delete(a.unacked, seq)
			continue
		}
		msgs = append(msgs, u.msg)
	}
	return msgs
}

// acked forgets the report with seq: the spoke has it.
func (a *Agent) acked(seq uint64) {
	a.mu.Lock()
	u := a.unacked[seq]
	delete(a.unacked, seq)
	a.mu.Unlock()
	if u != nil && u.acked != nil {
		u.acked()
	}
}

// sendNow sends msg on the stream held now, if there is one.
func (a *Agent) sendNow(msg *apiv1.NodeMessage) error {
	a.mu.Lock()
	send := a.send
	a.mu.Unlock()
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

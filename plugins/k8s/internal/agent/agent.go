// Package agent is this node's side of the stream to its cluster's spoke: it takes the checkpoint
// work the spoke sends, runs it through the daemon on this node, and reports how it went.
package agent

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"buf.build/gen/go/cedana/cedana/grpc/go/propagator/v1/propagatorv1grpc"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/containerd"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/k8s"
	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
	"buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/barrier"
	"github.com/cedana/cedana/pkg/client"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/cedana/cedana/pkg/metrics"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/restorereport"
	"github.com/cedana/cedana/pkg/version"
	"github.com/cedana/cedana/plugins/runc/pkg/runc"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// HOST_ROOT is where the helper pod mounts the node's root filesystem.
	HOST_ROOT = "/host"
	// The helper pod's own identity, which the spoke checks with the cluster.
	TOKEN_PATH = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	// A container's own CRIU options (JSON, e.g. {"file_locks": true}), on top of the node's
	// defaults for its dumps; cedana-oci-runtime applies them to its restores.
	CRIU_OPTS_ENV = "CEDANA_CRIU_OPTS"
	// Set by the kubelet's CRI on each container's OCI spec.
	CONTAINER_NAME_ANNOTATION = "io.kubernetes.cri.container-name"
)

var defaultDumpOpts = &criu.CriuOpts{
	LeaveRunning:      proto.Bool(true),
	TcpEstablished:    proto.Bool(true),
	TcpSkipInFlight:   proto.Bool(true),
	LinkRemap:         proto.Bool(true),
	ManageCgroups:     proto.Bool(true),
	ManageCgroupsMode: criu.CriuCgMode_CG_NONE.Enum(),
}

// Dumps and looks up containers on this node, and reaches checkpoint storage. The daemon's client.
type Daemon interface {
	Query(ctx context.Context, args *daemon.QueryReq, opts ...grpc.CallOption) (*daemon.QueryResp, error)
	Dump(ctx context.Context, args *daemon.DumpReq, opts ...grpc.CallOption) (*daemon.DumpResp, *profiling.Data, error)
	ListPath(ctx context.Context, args *daemon.ListPathReq, opts ...grpc.CallOption) (*daemon.ListPathResp, error)
	ReadPath(ctx context.Context, args *daemon.ReadPathReq, opts ...grpc.CallOption) (io.ReadCloser, error)
	DeletePath(ctx context.Context, args *daemon.DeletePathReq, opts ...grpc.CallOption) (*daemon.DeletePathResp, error)
	Compatibility(ctx context.Context, args *daemon.CompatibilityReq, opts ...grpc.CallOption) (*daemon.CompatibilityResp, error)
	Deprecate(ctx context.Context, args *daemon.DeprecateReq, opts ...grpc.CallOption) (*daemon.DeprecateResp, error)
	HealthCheck(ctx context.Context, args *daemon.HealthCheckReq, opts ...grpc.CallOption) (*daemon.HealthCheckResp, error)
}

var _ Daemon = (*client.Client)(nil)

type Agent struct {
	Daemon            Daemon
	Node              string
	ContainerdAddress string
	// Name of a container and the CRIU options it asks for (nil for none), from its OCI bundle.
	Container func(bundle string) (name string, opts *criu.CriuOpts, err error)
	// Where the node's runtime leaves its restore reports, as the helper sees it.
	RestoreReports string

	send    func(*apiv1.NodeMessage) error // of the stream held now; nil between streams
	mu      sync.Mutex                     // serializes send, and guards send and cancels
	cancels map[string]context.CancelFunc
}

// New returns this node's agent. It outlives the streams it holds: work started on one stream is
// reported on the next when the first has broken.
func New(cedana *client.Client, containerdAddress string) (*Agent, error) {
	node := os.Getenv("NODE_NAME")
	if node == "" {
		var err error
		if node, err = os.Hostname(); err != nil { // the helper runs with the host's network namespace
			return nil, err
		}
	}
	return &Agent{
		Daemon: cedana, Node: node, ContainerdAddress: containerdAddress, Container: container,
		RestoreReports: filepath.Join(HOST_ROOT, restorereport.Dir),
	}, nil
}

// Run holds the stream to the spoke at address until it breaks or ctx is done. The spoke must
// present a certificate signed by the CA in caPath: the helper sends it its service account token.
func (a *Agent) Run(ctx context.Context, address, caPath string) error {
	// Read each time: the spoke publishes its CA after it starts, and may replace it.
	ca, err := os.ReadFile(caPath)
	if err != nil {
		return fmt.Errorf("read the spoke's CA certificate: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return fmt.Errorf("no certificate in %s", caPath)
	}
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewClientTLSFromCert(roots, "")), grpc.WithPerRPCCredentials(podToken{}))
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

func container(bundle string) (string, *criu.CriuOpts, error) {
	spec, err := runc.LoadSpec(filepath.Join(HOST_ROOT, bundle, "config.json"))
	if err != nil {
		return "", nil, err
	}
	name := spec.Annotations[CONTAINER_NAME_ANNOTATION]
	var env []string
	if spec.Process != nil {
		env = spec.Process.Env
	}
	opts, err := ownCriuOpts(env)
	if err != nil {
		return "", nil, fmt.Errorf("container %s: %w", name, err)
	}
	return name, opts, nil
}

// ownCriuOpts are the CRIU options a container's environment asks for; nil for none.
func ownCriuOpts(env []string) (*criu.CriuOpts, error) {
	for _, kv := range env {
		if value, ok := strings.CutPrefix(kv, CRIU_OPTS_ENV+"="); ok && value != "" {
			opts := &criu.CriuOpts{}
			if err := protojson.Unmarshal([]byte(value), opts); err != nil {
				return nil, fmt.Errorf("invalid %s: %w", CRIU_OPTS_ENV, err)
			}
			return opts, nil
		}
	}
	return nil, nil
}

// dumpOpts are the node's defaults with a container's own options on top.
func dumpOpts(own *criu.CriuOpts) *criu.CriuOpts {
	opts := proto.Clone(defaultDumpOpts).(*criu.CriuOpts)
	if own != nil {
		proto.Merge(opts, own)
	}
	return opts
}

// The pod's service account token, read for each call as the kubelet rotates it.
type podToken struct{}

func (podToken) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	token, err := os.ReadFile(TOKEN_PATH)
	if err != nil {
		return nil, err
	}
	return map[string]string{"authorization": "Bearer " + string(token)}, nil
}

func (podToken) RequireTransportSecurity() bool { return true }

// How long the agent keeps trying to report, across streams: about as long as the spoke waits for
// a node before it gives the operation up.
const REPORT_FOR = 10 * time.Minute

// Serve says hello and then does the work that arrives, until recv fails. It does not wait for
// work in flight: that goes on, under ctx, and reports on the stream held when it ends.
func (a *Agent) Serve(ctx context.Context, send func(*apiv1.NodeMessage) error, recv func() (*apiv1.Work, error)) error {
	hello := apiv1.NodeHello_builder{
		Node: a.Node, Versions: map[string]string{"cedana": version.Version}, Parts: a.parts(ctx), RestoreReports: true,
	}.Build()
	if err := send(apiv1.NodeMessage_builder{Hello: hello}.Build()); err != nil {
		return err
	}
	log.Info().Str("node", a.Node).Msg("connected to the spoke")
	a.mu.Lock()
	a.send = send
	if a.cancels == nil {
		a.cancels = map[string]context.CancelFunc{}
	}
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.send = nil
		a.mu.Unlock()
	}()
	for {
		work, err := recv()
		if err != nil {
			return err
		}
		id := work.GetOperation().GetId()
		switch {
		case work.GetCancel():
			a.mu.Lock()
			if cancel := a.cancels[id]; cancel != nil {
				cancel()
			}
			a.mu.Unlock()
		case work.HasStorage():
			go a.storage(ctx, work.GetStorage())
		case work.HasCheckpoint():
			opCtx, cancel := context.WithCancel(ctx)
			a.mu.Lock()
			a.cancels[id] = cancel
			a.mu.Unlock()
			go func() {
				defer cancel()
				a.checkpoint(opCtx, work.GetOperation(), work.GetCheckpoint())
				a.mu.Lock()
				delete(a.cancels, id)
				a.mu.Unlock()
			}()
		}
	}
}

// RESTORE_REPORTS_KEPT is how long a restore's report waits for a stream to the spoke: past it,
// the spoke has given the restore up.
const RESTORE_REPORTS_KEPT = 24 * time.Hour

// Restores sends the spoke what this node's runtime reported of each restore it ran
// (restorereport), and removes each report once sent, until ctx is done. Reports wait while there
// is no stream.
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
			if time.Since(r.StartedAt) > RESTORE_REPORTS_KEPT {
				log.Warn().Str("operation_id", r.Operation).Msg("a restore report was never sent; removed")
				os.Remove(f)
				continue
			}
			err = errors.New("not connected")
			a.mu.Lock()
			if a.send != nil {
				err = a.send(apiv1.NodeMessage_builder{Operation: restoreOperation(r)}.Build())
			}
			a.mu.Unlock()
			if err == nil {
				log.Info().Str("operation_id", r.Operation).Str("task", r.Task).Str("outcome", r.Outcome).Msg("restore reported")
				os.Remove(f)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// restoreOperation is a runtime's report as the spoke takes it: one container of a restore.
func restoreOperation(r restorereport.Report) *apiv1.Operation {
	stage := apiv1.Stage_builder{
		Name: "restore", TaskId: r.Task, StartedAt: timestamppb.New(r.StartedAt),
		Duration: durationpb.New(time.Duration(r.DurationMs) * time.Millisecond), Bytes: r.Bytes, Error: r.Error,
	}.Build()
	op := apiv1.Operation_builder{
		Id: r.Operation, Kind: apiv1.OperationKind_OPERATION_KIND_RESTORE, State: apiv1.OperationState_OPERATION_STATE_SUCCEEDED,
		Stages: []*apiv1.Stage{stage},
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

func failed(reason apiv1.FailureReason, format string, a ...any) error {
	return &failure{reason, fmt.Errorf(format, a...)}
}

// checkpoint dumps this node's tasks of the execution and reports the outcome: the checkpoint as
// this node left it, when it wrote any of it, then the operation's end with the stages and storage
// metrics of each dump.
func (a *Agent) checkpoint(ctx context.Context, op *apiv1.Operation, work *apiv1.CheckpointWork) {
	id := op.GetId()
	log := log.With().Str("operation_id", id).Str("checkpoint_id", work.GetCheckpointId()).Logger()
	dumps, stages, err := a.dump(ctx, op, work)

	report := apiv1.Operation_builder{
		Id: id, CheckpointId: work.GetCheckpointId(), Stages: stages, StorageMetrics: storageMetrics(dumps),
		State: apiv1.OperationState_OPERATION_STATE_SUCCEEDED,
	}.Build()
	if err != nil {
		report.SetState(apiv1.OperationState_OPERATION_STATE_FAILED)
		report.SetFailureReason(apiv1.FailureReason_FAILURE_REASON_INTERNAL)
		if f := (*failure)(nil); errors.As(err, &f) {
			report.SetFailureReason(f.reason)
		}
		if ctx.Err() != nil {
			report.SetState(apiv1.OperationState_OPERATION_STATE_CANCELLED)
		}
		report.SetMessage(err.Error())
		log.Error().Err(err).Msg("checkpoint failed")
	} else {
		log.Info().Int("tasks", len(dumps)).Msg("checkpoint written")
	}
	if c := a.written(ctx, op, work, dumps, err != nil); c != nil {
		a.report(ctx, apiv1.NodeMessage_builder{Checkpoint: c}.Build())
	}
	a.report(ctx, apiv1.NodeMessage_builder{Operation: report}.Build())
}

// A task's dump, as the daemon answered it.
type dumped struct {
	task *apiv1.Task
	resp *daemon.DumpResp
}

// written is the checkpoint as this node left it; nil when it wrote none of it. A dump with a
// manifest is what storage holds. One without is still being stored, or failed when the checkpoint
// did: its manifest is written last, once its data is stored, so the next scan of storage finds
// what became of it.
func (a *Agent) written(ctx context.Context, op *apiv1.Operation, work *apiv1.CheckpointWork, dumps []dumped, broke bool) *apiv1.Checkpoint {
	if len(dumps) == 0 {
		return nil
	}
	var manifests []*daemon.Manifest
	var unfinished []dumped
	for _, d := range dumps {
		m, err := a.manifest(ctx, manifest.Path(d.resp.GetPaths()[0]))
		if err != nil {
			log.Debug().Err(err).Str("path", d.resp.GetPaths()[0]).Msg("no manifest yet")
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
			TaskId: d.task.GetId(), TaskName: d.task.GetName(), Node: a.Node, Path: d.resp.GetPaths()[0],
			StorageState: state, StorageTier: tierOf(d.resp.GetStorageTier()),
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
func storageMetrics(dumps []dumped) (metrics []*apiv1.StorageMetric) {
	for _, d := range dumps {
		reported := d.resp.GetStorageMetrics()
		for _, name := range slices.Sorted(maps.Keys(reported)) {
			metrics = append(metrics, apiv1.StorageMetric_builder{Name: name, TaskId: d.task.GetId(), Value: reported[name]}.Build())
		}
	}
	return metrics
}

// report sends msg on the stream to the spoke, waiting for the next one when there is none: an end
// the spoke never hears leaves the operation open until its deadline.
func (a *Agent) report(ctx context.Context, msg *apiv1.NodeMessage) {
	err := errors.New("not connected")
	for until := time.Now().Add(REPORT_FOR); time.Now().Before(until) && ctx.Err() == nil; {
		a.mu.Lock()
		if a.send != nil {
			err = a.send(msg)
		}
		a.mu.Unlock()
		if err == nil {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	log.Error().Err(err).Str("operation_id", msg.GetOperation().GetId()).Msg("could not report to the spoke")
}

// dump returns each task's dump that was written.
func (a *Agent) dump(ctx context.Context, op *apiv1.Operation, work *apiv1.CheckpointWork) (dumps []dumped, stages []*apiv1.Stage, err error) {
	id := op.GetId()
	ctx = metrics.WithOperation(ctx, id) // the daemon's spans name the operation
	w := work.GetWorkload()
	if len(w.GetExecutions()) != 1 {
		return nil, nil, failed(apiv1.FailureReason_FAILURE_REASON_INTERNAL, "the work names %d executions, not one", len(w.GetExecutions()))
	}
	exec := w.GetExecutions()[0]
	resp, err := a.Daemon.Query(ctx, &daemon.QueryReq{Type: "k8s", K8S: &k8s.QueryReq{
		Names: []string{exec.GetName()}, Namespace: w.GetNamespace(), ContainerType: "container",
	}})
	if err != nil {
		return nil, nil, fmt.Errorf("query the pod: %w", err)
	}
	if len(resp.GetK8S().GetPods()) == 0 {
		return nil, nil, failed(apiv1.FailureReason_FAILURE_REASON_NOT_FOUND, "no pod %s/%s on %s", w.GetNamespace(), exec.GetName(), a.Node)
	}
	// The query can answer with more than one pod: one restored from this one's checkpoint still
	// carries its name inside.
	pod := resp.GetK8S().GetPods()[0]
	for _, p := range resp.GetK8S().GetPods() {
		if p.GetUID() == exec.GetId() {
			pod = p
		}
	}
	if pod.GetUID() != exec.GetId() {
		return nil, nil, failed(apiv1.FailureReason_FAILURE_REASON_ID_MISMATCH, "pod %s/%s is now %s, not %s", w.GetNamespace(), exec.GetName(), pod.GetUID(), exec.GetId())
	}
	containers := map[string]*containerd.Containerd{}
	criuOpts := map[string]*criu.CriuOpts{}
	for _, c := range pod.GetContainerd() {
		name, opts, err := a.Container(c.GetRunc().GetBundle())
		if err != nil {
			return nil, nil, fmt.Errorf("read the spec of container %s: %w", c.GetID(), err)
		}
		containers[name], criuOpts[name] = c, dumpOpts(opts)
	}

	// Kept in every dump's manifest: once the pod is gone, this is what says where it came from.
	source, err := protojson.Marshal(w)
	if err != nil {
		return nil, nil, err
	}

	type result struct {
		dumped dumped
		stages []*apiv1.Stage
		err    error
	}
	// The daemon holds each container's dump right after CRIU has seized its processes, until
	// every container's has, so they are all stopped at the same moment.
	if n := len(exec.GetTasks()); n > 1 {
		ctx = barrier.WithGroup(ctx, id, n)
	}
	results := make(chan result, len(exec.GetTasks()))
	for _, task := range exec.GetTasks() {
		c := containers[task.GetName()]
		if c == nil {
			return nil, nil, failed(apiv1.FailureReason_FAILURE_REASON_NOT_FOUND, "pod %s has no container %s on %s", exec.GetName(), task.GetName(), a.Node)
		}
		c.Address, c.Image = a.ContainerdAddress, nil
		req := &daemon.DumpReq{
			Name: work.GetCheckpointId() + "-" + task.GetName(), Type: "containerd", Dir: work.GetStorage(),
			Criu: criuOpts[task.GetName()], Details: &daemon.Details{Containerd: c},
			Labels: map[string]string{
				manifest.LabelCheckpoint:     work.GetCheckpointId(),
				manifest.LabelCheckpointName: work.GetCheckpointName(),
				manifest.LabelOperation:      id,
				manifest.LabelPolicy:         op.GetPolicy(),
				manifest.LabelNode:           a.Node,
				manifest.LabelTask:           task.GetId(),
				manifest.LabelTaskName:       task.GetName(),
				manifest.LabelWorkload:       string(source),
				manifest.LabelSpec:           string(work.GetSpec()),
			},
		}
		go func() {
			resp, data, err := a.Daemon.Dump(ctx, req)
			results <- result{dumped: dumped{task, resp}, stages: stagesOf(data, task.GetId()), err: err}
		}()
	}
	for range exec.GetTasks() {
		r := <-results
		stages = append(stages, r.stages...)
		if r.err != nil {
			err = errors.Join(err, r.err)
			continue
		}
		dumps = append(dumps, r.dumped)
	}
	return dumps, stages, err
}

// The stage for what a dump does around its named parts: finding the container and reading its state.
const PREPARE_STAGE = "prepare"

// stagesOf sums a dump's profile into the operation's stages. The profile times every step by its
// function's name, under a category for the parts worth telling apart ("criu", "storage", "gpu"):
// a stage is a category, and the steps under none are the preparation.
func stagesOf(data *profiling.Data, taskID string) (stages []*apiv1.Stage) {
	if data == nil {
		return nil
	}
	profiling.Clean(data)
	profiling.Flatten(data)
	byName := map[string]*apiv1.Stage{}
	parallel := map[string]time.Duration{} // the longest parallel step counted so far, by stage
	for _, c := range data.Components {
		if c.Redundant {
			continue
		}
		name, _, categorized := strings.Cut(c.Name, ":")
		if !categorized && strings.ContainsAny(name, "./") {
			name = PREPARE_STAGE // a function's name; a category by itself is its heading
		}
		stage := byName[name]
		if stage == nil {
			stage = apiv1.Stage_builder{Name: name, TaskId: taskID, Duration: durationpb.New(0)}.Build()
			byName[name] = stage
			stages = append(stages, stage)
		}
		// Steps that ran side by side (the shards of a dump) took as long as the longest of them.
		took := time.Duration(c.Duration)
		if c.Parallel {
			took = max(took-parallel[name], 0)
			parallel[name] += took
		}
		stage.SetDuration(durationpb.New(stage.GetDuration().AsDuration() + took))
		stage.SetBytes(stage.GetBytes() + c.IO)
	}
	return stages
}

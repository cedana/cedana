// Package agent is the Kubernetes helper's node agent: the shared one (nodeagent), dumping a pod's
// containers through containerd.
package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/containerd"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/k8s"
	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
	"buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/barrier"
	"github.com/cedana/cedana/pkg/client"
	"github.com/cedana/cedana/pkg/metrics"
	"github.com/cedana/cedana/pkg/nodeagent"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/restorereport"
	"github.com/cedana/cedana/plugins/runc/pkg/runc"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	// HOST_ROOT is where the helper pod mounts the node's root filesystem.
	HOST_ROOT = "/host"
	// The helper pod's own identity, which the spoke checks with the cluster.
	TOKEN_PATH = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	// DOOR_TOKEN_PATH is where the door's token is kept on the host (mounted at /host).
	DOOR_TOKEN_PATH = "/host/run/cedana/door-token"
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

// Daemon is the daemon's client as the helper uses it: to reach storage, and to find and dump
// containers.
type Daemon interface {
	nodeagent.Daemon
	Query(ctx context.Context, args *daemon.QueryReq, opts ...grpc.CallOption) (*daemon.QueryResp, error)
	Dump(ctx context.Context, args *daemon.DumpReq, opts ...grpc.CallOption) (*daemon.DumpResp, *profiling.Data, error)
}

var _ Daemon = (*client.Client)(nil)

// Pods dumps a pod's containers through containerd.
type Pods struct {
	Daemon            Daemon
	Node              string
	ContainerdAddress string
	// Name of a container and the CRIU options it asks for (nil for none), from its OCI bundle.
	Container func(bundle string) (name string, opts *criu.CriuOpts, err error)
}

// New returns this node's agent. It outlives the streams it holds: work started on one stream is
// reported on the next when the first has broken.
func New(cedana *client.Client, containerdAddress string) (*nodeagent.Agent, error) {
	node := os.Getenv("NODE_NAME")
	if node == "" {
		var err error
		if node, err = os.Hostname(); err != nil { // the helper runs with the host's network namespace
			return nil, err
		}
	}
	return newAgent(cedana, node, &Pods{Daemon: cedana, Node: node, ContainerdAddress: containerdAddress, Container: container}), nil
}

func newAgent(d Daemon, node string, pods *Pods) *nodeagent.Agent {
	return &nodeagent.Agent{
		Daemon: d, Node: node, Dumper: pods, Credentials: podToken{},
		RestoreReports: filepath.Join(HOST_ROOT, restorereport.Dir),
	}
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
	token, err := PodToken()
	if err != nil {
		return nil, err
	}
	return map[string]string{"authorization": "Bearer " + token}, nil
}

func (podToken) RequireTransportSecurity() bool { return true }

// PodToken is the helper pod's service account token, read each time as the kubelet rotates it.
func PodToken() (string, error) {
	token, err := os.ReadFile(TOKEN_PATH)
	return string(token), err
}

// Dump dumps the execution's containers on this node, each held right after CRIU has seized its
// processes until every one's has, so they are all stopped at the same moment.
func (p *Pods) Dump(ctx context.Context, op *apiv1.Operation, work *apiv1.CheckpointWork) (dumps []nodeagent.Dumped, stages []*apiv1.Stage, err error) {
	started := time.Now()
	id := op.GetId()
	ctx = metrics.WithOperation(ctx, id) // the daemon's spans and logs name the operation
	w := work.GetWorkload()
	if len(w.GetExecutions()) != 1 {
		return nil, nil, nodeagent.Failed(apiv1.FailureReason_FAILURE_REASON_INTERNAL, "the work names %d executions, not one", len(w.GetExecutions()))
	}
	exec := w.GetExecutions()[0]
	resp, err := p.Daemon.Query(ctx, &daemon.QueryReq{Type: "k8s", K8S: &k8s.QueryReq{
		Names: []string{exec.GetName()}, Namespace: w.GetNamespace(), ContainerType: "container",
	}})
	if err != nil {
		return nil, nil, fmt.Errorf("query the pod: %w", err)
	}
	if len(resp.GetK8S().GetPods()) == 0 {
		return nil, nil, nodeagent.Failed(apiv1.FailureReason_FAILURE_REASON_NOT_FOUND, "no pod %s/%s on %s", w.GetNamespace(), exec.GetName(), p.Node)
	}
	// The query can answer with more than one pod: one restored from this one's checkpoint still
	// carries its name inside.
	pod := resp.GetK8S().GetPods()[0]
	for _, candidate := range resp.GetK8S().GetPods() {
		if candidate.GetUID() == exec.GetId() {
			pod = candidate
		}
	}
	if pod.GetUID() != exec.GetId() {
		return nil, nil, nodeagent.Failed(apiv1.FailureReason_FAILURE_REASON_ID_MISMATCH, "pod %s/%s is now %s, not %s", w.GetNamespace(), exec.GetName(), pod.GetUID(), exec.GetId())
	}
	containers := map[string]*containerd.Containerd{}
	criuOpts := map[string]*criu.CriuOpts{}
	for _, c := range pod.GetContainerd() {
		name, opts, err := p.Container(c.GetRunc().GetBundle())
		if err != nil {
			return nil, nil, fmt.Errorf("read the spec of container %s: %w", c.GetID(), err)
		}
		containers[name], criuOpts[name] = c, dumpOpts(opts)
	}

	type result struct {
		dumped nodeagent.Dumped
		stages []*apiv1.Stage
		err    error
	}
	if n := len(exec.GetTasks()); n > 1 {
		ctx = barrier.WithGroup(ctx, id, n)
	}
	// Every container is found before any is dumped: a dump started is waited for.
	for _, task := range exec.GetTasks() {
		if containers[task.GetName()] == nil {
			return nil, nil, nodeagent.Failed(apiv1.FailureReason_FAILURE_REASON_NOT_FOUND, "pod %s has no container %s on %s", exec.GetName(), task.GetName(), p.Node)
		}
	}
	results := make(chan result, len(exec.GetTasks()))
	for _, task := range exec.GetTasks() {
		c := containers[task.GetName()]
		c.Address, c.Image = p.ContainerdAddress, nil
		req := &daemon.DumpReq{
			Name: work.GetCheckpointId() + "-" + task.GetName(), Type: "containerd", Dir: work.GetStorage(),
			Criu: criuOpts[task.GetName()], Details: &daemon.Details{Containerd: c},
			Labels: nodeagent.Labels(op, work, task, p.Node),
		}
		go func() {
			resp, data, err := p.Daemon.Dump(metrics.WithTask(ctx, task.GetId()), req)
			results <- result{dumped: nodeagent.Dumped{Task: task, Resp: resp}, stages: nodeagent.StagesOf(id, data, task.GetId(), started), err: err}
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

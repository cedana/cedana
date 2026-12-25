// Package helper is the Kubernetes helper: the shared one (pkg/helper), dumping a pod's
// containers through containerd.
package helper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/containerd"
	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/k8s"
	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
	"buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/internal/cedana/gpu"
	"github.com/cedana/cedana/pkg/barrier"
	"github.com/cedana/cedana/pkg/client"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/helper"
	"github.com/cedana/cedana/pkg/metrics"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/restorereport"
	"github.com/cedana/cedana/plugins/runc/pkg/runc"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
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

// Daemon is the daemon's client as the helper uses it: to reach storage, and to find and dump
// containers.
type Daemon interface {
	helper.Daemon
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

// New returns this node's helper. It outlives the streams it holds: work started on one stream is
// reported on the next when the first has broken.
func New(cedana *client.Client, containerdAddress string) (*helper.Helper, error) {
	node := os.Getenv("NODE_NAME")
	if node == "" {
		var err error
		if node, err = os.Hostname(); err != nil { // the helper runs with the host's network namespace
			return nil, err
		}
	}
	return newHelper(cedana, node, &Pods{Daemon: cedana, Node: node, ContainerdAddress: containerdAddress, Container: container}), nil
}

func newHelper(d Daemon, node string, pods *Pods) *helper.Helper {
	return &helper.Helper{
		Daemon: d, Node: node, Dumper: pods, Credentials: podToken{},
		RestoreReports: filepath.Join(HOST_ROOT, restorereport.Dir), GPUs: gpu.Devices,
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

// Options of CRIU that are only about what the container has: whoever makes a container, or its image,
// sets them. The others name files, commands and mounts of the node, where CRIU is root.
// cedana-oci-runtime takes the same for its restores.
var ownCriuOptions = []protoreflect.Name{
	"ext_unix_sk", "file_locks", "force_irmap", "ghost_limit", "link_remap", "orphan_pts_master", "shell_job",
	"tcp_close", "tcp_established", "tcp_skip_in_flight",
}

// ownCriuOpts are the CRIU options a container's environment asks for; nil for none.
func ownCriuOpts(env []string) (*criu.CriuOpts, error) {
	for _, kv := range slices.Backward(env) { // the last one is the container's, after its image's
		if value, ok := strings.CutPrefix(kv, CRIU_OPTS_ENV+"="); ok && value != "" {
			opts := &criu.CriuOpts{}
			if err := protojson.Unmarshal([]byte(value), opts); err != nil {
				return nil, fmt.Errorf("invalid %s: %w", CRIU_OPTS_ENV, err)
			}
			var err error
			opts.ProtoReflect().Range(func(field protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
				if !slices.Contains(ownCriuOptions, field.Name()) {
					err = fmt.Errorf("invalid %s: a container may not set %s, only %v", CRIU_OPTS_ENV, field.Name(), ownCriuOptions)
				}
				return err == nil
			})
			if err != nil {
				return nil, err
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

// KeepSpokeCA keeps the certificate of the spoke's CA, at path in this pod, on the node beside its config:
// cedana-oci-runtime checks with it that the spoke asked for a restore. It returns once it is there, and
// goes on until ctx is done, for a spoke that lost its data has another.
func KeepSpokeCA(ctx context.Context, path string) error {
	to := filepath.Join(HOST_ROOT, config.DIR_PATH, "spoke-ca.crt")
	kept, err := keepCA(path, to, nil)
	if err != nil {
		return err
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Minute):
			}
			now, err := keepCA(path, to, kept)
			if err != nil {
				log.Warn().Err(err).Msg("the spoke's CA certificate is not kept on the node")
				continue
			}
			kept = now
		}
	}()
	return nil
}

// keepCA copies the certificate at path to another, whole, unless it is the one kept there.
func keepCA(path, to string, kept []byte) ([]byte, error) {
	ca, err := os.ReadFile(path)
	if err != nil || bytes.Equal(ca, kept) {
		return kept, err
	}
	if err := os.MkdirAll(filepath.Dir(to), config.DIR_PERM); err != nil {
		return kept, err
	}
	if err := os.WriteFile(to+".tmp", ca, 0o644); err != nil {
		return kept, err
	}
	return ca, os.Rename(to+".tmp", to)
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
func (p *Pods) Dump(ctx context.Context, op *apiv1.Operation, work *apiv1.CheckpointWork) (dumps []helper.Dumped, stages []*apiv1.Stage, err error) {
	started := time.Now()
	id := op.GetId()
	ctx = metrics.WithOperation(ctx, id) // the daemon's spans and logs name the operation
	w := work.GetWorkload()
	if len(w.GetExecutions()) != 1 {
		return nil, nil, helper.Failed(apiv1.FailureReason_FAILURE_REASON_INTERNAL, "the work names %d executions, not one", len(w.GetExecutions()))
	}
	exec := w.GetExecutions()[0]
	resp, err := p.Daemon.Query(ctx, &daemon.QueryReq{Type: "k8s", K8S: &k8s.QueryReq{
		Names: []string{exec.GetName()}, Namespace: w.GetNamespace(), ContainerType: "container",
	}})
	if err != nil {
		return nil, nil, fmt.Errorf("query the pod: %w", err)
	}
	if len(resp.GetK8S().GetPods()) == 0 {
		return nil, nil, helper.Failed(apiv1.FailureReason_FAILURE_REASON_NOT_FOUND, "no pod %s/%s on %s", w.GetNamespace(), exec.GetName(), p.Node)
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
		return nil, nil, helper.Failed(apiv1.FailureReason_FAILURE_REASON_ID_MISMATCH, "pod %s/%s is now %s, not %s", w.GetNamespace(), exec.GetName(), pod.GetUID(), exec.GetId())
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
		dumped helper.Dumped
		stages []*apiv1.Stage
		err    error
	}
	if n := len(exec.GetTasks()); n > 1 {
		ctx = barrier.WithGroup(ctx, id, n)
	}
	// Every container is found before any is dumped: a dump started is waited for.
	for _, task := range exec.GetTasks() {
		if containers[task.GetName()] == nil {
			return nil, nil, helper.Failed(apiv1.FailureReason_FAILURE_REASON_NOT_FOUND, "pod %s has no container %s on %s", exec.GetName(), task.GetName(), p.Node)
		}
	}
	results := make(chan result, len(exec.GetTasks()))
	for _, task := range exec.GetTasks() {
		c := containers[task.GetName()]
		c.Address, c.Image = p.ContainerdAddress, nil
		req := &daemon.DumpReq{
			Name: work.GetCheckpointId() + "-" + task.GetName(), Type: "containerd", Dir: work.GetCheckpointDir(),
			Criu: criuOpts[task.GetName()], Details: &daemon.Details{Containerd: c},
			Labels: helper.Labels(op, work, task, p.Node),
		}
		go func() {
			resp, data, err := p.Daemon.Dump(metrics.WithTask(ctx, task.GetId()), req)
			results <- result{dumped: helper.Dumped{Task: task, Resp: resp}, stages: helper.StagesOf(id, data, task.GetId(), started), err: err}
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

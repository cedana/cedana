package eventstream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	propagatorsdk "github.com/cedana/cedana-propagator-sdk/go"
	"github.com/cedana/cedana/pkg/client"
	"github.com/cedana/cedana/pkg/config"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Poll serves checkpoint requests that an in-cluster spoke queues for this node, in place of the
// RabbitMQ broadcast: no broker and no inbound connection to the node.
func Poll(ctx context.Context, cedana *client.Client, propagator *propagatorsdk.ApiClient, containerdAddress string) error {
	// The spoke queues by Kubernetes node name; the hostname matches it on most clusters.
	node := os.Getenv("NODE_NAME")
	if node == "" {
		var err error
		if node, err = os.Hostname(); err != nil { // the helper runs with the host's network namespace
			return err
		}
	}
	es := &EventStream{cedana: cedana, propagator: propagator, node: node, containerdAddress: containerdAddress, polling: true}
	go es.pollDeletes(ctx)
	path := "/v1/checkpoint/requests?node=" + url.QueryEscape(node)
	for ctx.Err() == nil {
		var reqs []checkpointReq
		body, err := es.do(ctx, http.MethodGet, path, nil)
		if err == nil {
			err = json.Unmarshal(body, &reqs)
		}
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			log.Warn().Err(err).Msg("failed to poll for checkpoint requests")
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
			continue
		}
		for _, req := range reqs {
			l := log.With().Str("action_id", req.ActionId).Str("kind", req.Kind).Str("pod", req.PodName).Str("namespace", req.Namespace).Logger()
			go es.checkpoint(l.WithContext(ctx), req)
		}
	}
	return ctx.Err()
}

// deleteReq is a checkpoint the spoke no longer needs; deleteResp reports the deletion.
type deleteReq struct {
	ActionID       string `json:"action_id"`
	CheckpointPath string `json:"checkpoint_path"`
}

type deleteResp struct {
	ActionID string `json:"action_id"`
	Node     string `json:"node"`
	Error    string `json:"error,omitempty"`
}

// pollDeletes deletes the checkpoints the spoke queues for this node. A separate route from
// checkpoint requests, so helpers without it never take a delete for a dump.
func (es *EventStream) pollDeletes(ctx context.Context) {
	path := "/v1/checkpoint/deletes?node=" + url.QueryEscape(es.node)
	for ctx.Err() == nil {
		var reqs []deleteReq
		body, err := es.do(ctx, http.MethodGet, path, nil)
		if err == nil {
			err = json.Unmarshal(body, &reqs)
		}
		if err != nil {
			if ctx.Err() == nil {
				log.Warn().Err(err).Msg("failed to poll for checkpoint deletions")
				select {
				case <-ctx.Done():
				case <-time.After(30 * time.Second):
				}
			}
			continue
		}
		for _, req := range reqs {
			resp := deleteResp{ActionID: req.ActionID, Node: es.node}
			_, err := es.cedana.DeletePath(ctx, &daemon.DeletePathReq{Path: req.CheckpointPath})
			if err != nil && status.Code(err) != codes.NotFound { // already gone is deleted
				resp.Error = status.Convert(err).Message()
			}
			log.Info().Str("action_id", req.ActionID).Str("path", req.CheckpointPath).Str("error", resp.Error).Msg("checkpoint deletion")
			data, _ := json.Marshal(resp)
			if _, err := es.do(ctx, http.MethodPost, "/v1/checkpoint/deletes", data); err != nil && ctx.Err() == nil {
				log.Warn().Err(err).Str("action_id", req.ActionID).Msg("failed to report checkpoint deletion")
			}
		}
	}
}

// Longer than the spoke's long-poll wait, so a stalled connection is retried.
var pollClient = &http.Client{Timeout: time.Minute}

func (es *EventStream) do(ctx context.Context, method, path string, data []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, es.propagator.RequestAdapter.GetBaseUrl()+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+config.Global.Connection.AuthToken)
	req.Header.Set("Content-Type", "application/json")
	res, err := pollClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s: %s: %s", method, path, res.Status, bytes.TrimSpace(body))
	}
	return body, nil
}

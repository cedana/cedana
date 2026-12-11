package eventstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

// A dump's result is retried this long, backing off to reportRetryMax between tries: past a spoke
// restart or rollout, which leaves nothing listening for a minute or more.
var reportRetryFor, reportRetryFirst, reportRetryMax = 10 * time.Minute, time.Second, 15 * time.Second

// retryReport calls post until it succeeds, fails in a way a retry can't fix (a 4xx other than
// 429), or reportRetryFor passes.
func retryReport(ctx context.Context, post func() error) error {
	deadline, wait := time.Now().Add(reportRetryFor), reportRetryFirst
	for {
		err := post()
		var he *httpError
		if err == nil || ctx.Err() != nil || time.Now().After(deadline) ||
			(errors.As(err, &he) && he.code < 500 && he.code != http.StatusTooManyRequests) {
			return err
		}
		log.Warn().Err(err).Dur("retry_in", wait).Msg("failed to report checkpoint result")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait = min(2*wait, reportRetryMax)
	}
}

// httpError is a response the spoke sent with an error status.
type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }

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
		return nil, &httpError{res.StatusCode, fmt.Sprintf("%s %s: %s: %s", method, path, res.Status, bytes.TrimSpace(body))}
	}
	return body, nil
}

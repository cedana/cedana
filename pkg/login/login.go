// Package login is how a machine that is in no cluster reaches Cedana Cloud: `cedana login` keeps
// the token a person made in the Cedana UI in the config, and it is traded for a credential
// whenever something needs one. What it may then fetch is up to its organization's agreement.
package login

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/cedana/cedana/pkg/version"
	"github.com/google/uuid"
)

// What Cedana Cloud calls a machine with only the cedana binary
const kind = "standalone"

// Credential is what Cedana Cloud gives this machine for its token
type Credential struct {
	Token        string    `json:"token"`
	ExpiresAt    time.Time `json:"expiresAt"`
	Capabilities []string  `json:"capabilities"`
}

var (
	client = &http.Client{Timeout: 30 * time.Second}

	mu   sync.Mutex
	kept struct { // the last credential, and the token it is for
		token string
		*Credential
	}
)

// Get returns a credential for the config's token, the last one while it is good for long enough
func Get(ctx context.Context) (*Credential, error) {
	mu.Lock()
	defer mu.Unlock()
	token := config.Token()
	if kept.Credential != nil && kept.token == token && time.Until(kept.ExpiresAt) > time.Hour {
		return kept.Credential, nil
	}
	credential, err := enroll(ctx, token)
	if err != nil {
		return nil, err
	}
	kept.token, kept.Credential = token, credential
	return credential, nil
}

// Login logs this machine in with the token, in place of the one it has, and keeps it in the config
func Login(ctx context.Context, token string) (*Credential, error) {
	credential, err := enroll(ctx, token)
	if err != nil {
		return nil, err
	}
	if old := config.Token(); old != "" && old != token {
		_ = deregister(ctx, old) // it stays listed in the UI until someone removes it there
	}
	if err := config.SaveToken(token); err != nil {
		return nil, fmt.Errorf("failed to keep the login: %w", err)
	}
	return credential, nil
}

func enroll(ctx context.Context, token string) (*Credential, error) {
	id, err := machineID(ctx, token)
	if err != nil {
		return nil, err
	}
	name, _ := os.Hostname()
	credential := &Credential{}
	return credential, call(ctx, "enroll", map[string]string{
		"enrollmentToken": token, "clusterId": id, "name": name, "kind": kind, "release": version.Version,
	}, credential)
}

func deregister(ctx context.Context, token string) error {
	id, err := machineID(ctx, token)
	if err != nil {
		return err
	}
	return call(ctx, "deregister", map[string]string{"enrollmentToken": token, "clusterId": id}, nil)
}

// machineID is this login's: another machine can't use its token, and a machine that lost its config, or
// another container of the same host, logs in anew with its own. It doesn't give away the host's id.
func machineID(ctx context.Context, token string) (string, error) {
	host, err := utils.GetHost(ctx)
	if err != nil {
		return "", err
	}
	if host.ID == "" {
		return "", errors.New("this machine has no id (/etc/machine-id)")
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("cedana login "+host.ID+" "+token)).String(), nil
}

func call(ctx context.Context, action string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(config.Global.CloudURL, "/")+"/v1/clusters:"+action, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("could not reach Cedana Cloud: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return errors.New(utils.HTTPErrorMessage(resp.Status, data))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

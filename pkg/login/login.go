// Package login is how a machine that is in no cluster reaches Cedana Cloud: with an access key, which
// `cedana login` keeps in the config. What it may then fetch is up to its organization's agreement.
package login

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
	"strings"
	"time"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/utils"
)

// How often Cedana Cloud is asked whether a login was approved
var interval = 3 * time.Second

var client = &http.Client{Timeout: 30 * time.Second}

// Key is an access key and whose it is, as Cedana Cloud says
type Key struct {
	Key struct {
		Name   string `json:"name"`
		Kind   string `json:"kind"`
		Secret string `json:"secret"`
	} `json:"key"`
	Organization struct {
		Name         string   `json:"name"`
		Capabilities []string `json:"capabilities"`
	} `json:"organization"`
}

// Pending is a login that waits for a person to approve its code
type Pending struct {
	Code      string    `json:"code"`
	Secret    string    `json:"secret"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// Start begins a login of this machine
func Start(ctx context.Context) (*Pending, error) {
	name, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	pending := &Pending{}
	return pending, call(ctx, http.MethodPost, "/v1/logins", "", map[string]string{"machine": name}, pending)
}

// Site is the organization's Cedana UI at an address as a person types it
func Site(address string) (string, error) {
	if !strings.Contains(address, "://") {
		address = "https://" + address
	}
	at, err := url.Parse(address)
	if err != nil || at.Host == "" || !strings.Contains(at.Host, ".") {
		return "", fmt.Errorf("%q is not the address of a Cedana UI, such as acme.cedana.ai", strings.TrimPrefix(address, "https://"))
	}
	return at.Scheme + "://" + at.Host, nil
}

// URL is where the code is approved: a page of the organization's Cedana UI
func (p *Pending) URL(site string) string { return site + "/approve?code=" + p.Code }

// unansweredError is why a call may do better when it is made again: Cedana Cloud was not reached, or is
// in trouble for a moment
type unansweredError struct{ error }

func (e unansweredError) Unwrap() error { return e.error }

// Wait returns the machine's access key once the login is approved. Asked again, Cedana Cloud answers the
// same key again, so an answer that is lost does no harm.
func (p *Pending) Wait(ctx context.Context) (*Key, error) {
	for {
		var answer struct {
			State string `json:"state"`
			Key   *Key   `json:"key"`
		}
		err := call(ctx, http.MethodPost, "/v1/logins:finish", "", map[string]string{"secret": p.Secret}, &answer)
		switch {
		case errors.As(err, new(unansweredError)):
			if time.Now().After(p.ExpiresAt) {
				return nil, err
			}
		case err != nil:
			return nil, err
		case answer.State == "approved" && answer.Key != nil:
			return answer.Key, nil
		case answer.State == "refused":
			return nil, errors.New("the login was refused")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
	}
}

// Check returns whose the access key is
func Check(ctx context.Context, secret string) (*Key, error) {
	key := &Key{}
	return key, call(ctx, http.MethodGet, "/v1/access-key", secret, nil, key)
}

// Keep logs this machine in with the access key, in place of the one it has, which is removed
func Keep(ctx context.Context, secret string) error {
	old := config.AccessKey()
	if err := config.SaveAccessKey(secret); err != nil {
		return fmt.Errorf("failed to keep the login: %w", err)
	}
	if old != "" && old != secret {
		_ = remove(ctx, old) // it stays listed in the UI until someone removes it there
	}
	return nil
}

// Logout removes the machine's access key, here and at Cedana Cloud. The error is why it may still be there.
func Logout(ctx context.Context) (still error, err error) {
	secret := config.AccessKey()
	if err := config.SaveAccessKey(""); err != nil {
		return nil, err
	}
	return remove(ctx, secret), nil
}

func remove(ctx context.Context, secret string) error {
	return call(ctx, http.MethodDelete, "/v1/access-key", secret, nil, nil)
}

func call(ctx context.Context, method, path, secret string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(config.Global.CloudURL, "/")+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	resp, err := client.Do(req)
	if err != nil {
		return unansweredError{fmt.Errorf("could not reach Cedana Cloud: %w", err)}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return unansweredError{fmt.Errorf("could not read Cedana Cloud's answer: %w", err)}
	}
	if resp.StatusCode != http.StatusOK {
		err := errors.New(utils.HTTPErrorMessage(resp.Status, data))
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			return unansweredError{err}
		}
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

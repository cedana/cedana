package cmd

// Checkpoint signing keys in Kubernetes: one Secret for the cluster holds every key as
// <name>.key (private) and <name>.pub. The chart mounts it on the helper, which copies what
// its node signs with and trusts to the host, where the daemon runs.

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cedana/cedana/pkg/manifest"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

const (
	// What the chart sets on the helper: where the Secret is mounted, the name of the key
	// this node signs with, and the names of the keys it trusts (comma-separated)
	KEYS_DIR_ENV     = "CEDANA_K8S_CHECKPOINT_KEYS"
	SIGNING_KEY_ENV  = "CEDANA_K8S_CHECKPOINT_SIGNING_KEY"
	TRUSTED_KEYS_ENV = "CEDANA_K8S_CHECKPOINT_TRUSTED_KEYS"

	// Where the keys are on the host
	HOST_KEYS_DIR = "/etc/cedana/keys"

	SERVICE_ACCOUNT_DIR = "/var/run/secrets/kubernetes.io/serviceaccount"

	// How long the helper waits for a key that is named but not yet in the mounted Secret
	KEYS_WAIT = 3 * time.Minute
)

func init() {
	HelperCmd.AddCommand(keygenCmd)
}

var keygenCmd = &cobra.Command{
	Use:   "keygen <secret> <name>...",
	Short: "Generate the checkpoint signing keys that a Secret does not hold yet (run in the cluster)",
	Args:  cobra.MinimumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		api, err := inCluster()
		if err != nil {
			return err
		}
		added, err := api.ensureKeys(cmd.Context(), args[0], args[1:])
		if err != nil {
			return err
		}
		log.Info().Str("secret", args[0]).Strs("generated", added).Msg("checkpoint signing keys are in place")
		return nil
	},
}

// The few calls made of the Kubernetes API, as the pod's service account
type kubeAPI struct {
	url, namespace, token string
	client                *http.Client
}

func inCluster() (*kubeAPI, error) {
	read := func(name string) (string, error) {
		data, err := os.ReadFile(filepath.Join(SERVICE_ACCOUNT_DIR, name))
		return strings.TrimSpace(string(data)), err
	}
	token, err := read("token")
	if err != nil {
		return nil, fmt.Errorf("not running in a Kubernetes pod with a service account: %w", err)
	}
	namespace, err := read("namespace")
	if err != nil {
		return nil, err
	}
	ca, err := os.ReadFile(filepath.Join(SERVICE_ACCOUNT_DIR, "ca.crt"))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("the service account's ca.crt holds no certificate")
	}
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT are not set")
	}
	return &kubeAPI{
		url:       "https://" + net.JoinHostPort(host, port),
		namespace: namespace,
		token:     token,
		client: &http.Client{
			Timeout:   30 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
		},
	}, nil
}

// do returns the status and body of a request for a Secret (name "" for the collection)
func (k *kubeAPI) do(ctx context.Context, method, name, contentType string, body any) (int, []byte, error) {
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		payload = bytes.NewReader(data)
	}
	url := k.url + "/api/v1/namespaces/" + k.namespace + "/secrets"
	if name != "" {
		url += "/" + name
	}
	req, err := http.NewRequestWithContext(ctx, method, url, payload)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+k.token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return resp.StatusCode, data, err
}

// ensureKeys generates each of the named keys that the Secret does not hold, creating the
// Secret if there is none, and returns the names of those it generated. A key that is there
// is never replaced: checkpoints signed with it must go on being accepted.
func (k *kubeAPI) ensureKeys(ctx context.Context, secret string, names []string) (added []string, err error) {
	code, body, err := k.do(ctx, http.MethodGet, secret, "", nil)
	if err != nil {
		return nil, err
	}
	var existing struct {
		Data map[string][]byte `json:"data"`
	}
	switch code {
	case http.StatusOK:
		if err := json.Unmarshal(body, &existing); err != nil {
			return nil, err
		}
	case http.StatusNotFound:
	default:
		return nil, fmt.Errorf("failed to read secret %s: %d %s", secret, code, body)
	}

	scratch, err := os.MkdirTemp("", "cedana-keys-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch)

	data := map[string][]byte{}
	for _, name := range names {
		if name == "" || strings.ContainsAny(name, "/.") {
			return nil, fmt.Errorf("invalid key name %q", name)
		}
		_, private := existing.Data[name+".key"]
		_, public := existing.Data[name+".pub"]
		if private != public {
			return nil, fmt.Errorf("secret %s holds only one half of key %s", secret, name)
		}
		if _, generated := data[name+".key"]; private || generated {
			continue
		}
		path := filepath.Join(scratch, name)
		if _, err := manifest.GenerateKey(path); err != nil {
			return nil, err
		}
		for file, as := range map[string]string{path: name + ".key", path + ".pub": name + ".pub"} {
			if data[as], err = os.ReadFile(file); err != nil {
				return nil, err
			}
		}
		added = append(added, name)
	}
	if len(added) == 0 {
		return nil, nil
	}

	if code == http.StatusNotFound {
		code, body, err = k.do(ctx, http.MethodPost, "", "application/json", map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata":   map[string]any{"name": secret, "labels": map[string]string{"app.kubernetes.io/managed-by": "cedana"}},
			"type":       "Opaque",
			"data":       data,
		})
	} else {
		code, body, err = k.do(ctx, http.MethodPatch, secret, "application/merge-patch+json", map[string]any{"data": data})
	}
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK && code != http.StatusCreated {
		return nil, fmt.Errorf("failed to write secret %s: %d %s", secret, code, body)
	}
	return added, nil
}

// installKeys copies, from the Secret mounted at dir, the private key named signing and the
// public keys named in trusted to HOST_KEYS_DIR under hostRoot, for root alone, in place of
// what an earlier run left there. It returns their paths as the host sees them, for
// checkpoint.signing_key and checkpoint.trusted_keys.
func installKeys(dir, hostRoot, signing string, trusted []string) (signingKey, trustedKeys string, err error) {
	if signing == "" || len(trusted) == 0 {
		return "", "", fmt.Errorf("%s and %s must name the keys to use from %s", SIGNING_KEY_ENV, TRUSTED_KEYS_ENV, dir)
	}
	target := filepath.Join(hostRoot, HOST_KEYS_DIR)
	next := target + ".new"
	if err := os.RemoveAll(next); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(filepath.Join(next, "trusted"), 0o700); err != nil {
		return "", "", err
	}
	defer os.RemoveAll(next)

	copy := func(from, to string, mode os.FileMode) error {
		data, err := os.ReadFile(filepath.Join(dir, from))
		if err != nil {
			return fmt.Errorf("checkpoint key %s is not in the secret: %w", from, err)
		}
		return os.WriteFile(filepath.Join(next, to), data, mode)
	}
	if err := copy(signing+".key", "signing.key", 0o600); err != nil {
		return "", "", err
	}
	for _, name := range trusted {
		if err := copy(name+".pub", filepath.Join("trusted", name+".pub"), 0o600); err != nil {
			return "", "", err
		}
	}

	// The daemon may be verifying a checkpoint: it finds either the old keys or the new
	if _, err := os.Stat(target); err == nil {
		err = unix.Renameat2(unix.AT_FDCWD, next, unix.AT_FDCWD, target, unix.RENAME_EXCHANGE)
		if err != nil {
			return "", "", err
		}
	} else if err := os.Rename(next, target); err != nil {
		return "", "", err
	}
	return filepath.Join(HOST_KEYS_DIR, "signing.key"), filepath.Join(HOST_KEYS_DIR, "trusted"), nil
}

// useMountedKeys puts the keys the chart mounted (if it did) on the host, and has the host's
// config, written from this environment, point at them
func useMountedKeys() error {
	dir := os.Getenv(KEYS_DIR_ENV)
	if dir == "" {
		return nil
	}
	trusted := strings.FieldsFunc(os.Getenv(TRUSTED_KEYS_ENV), func(r rune) bool { return r == ',' || r == ' ' })
	signingKey, trustedKeys, err := installKeys(dir, "/host", os.Getenv(SIGNING_KEY_ENV), trusted)
	// A key that was only just generated takes the kubelet a while to bring to the mount
	for waited := time.Duration(0); errors.Is(err, fs.ErrNotExist) && waited < KEYS_WAIT; waited += 5 * time.Second {
		log.Info().Err(err).Msg("waiting for the checkpoint signing keys")
		time.Sleep(5 * time.Second)
		signingKey, trustedKeys, err = installKeys(dir, "/host", os.Getenv(SIGNING_KEY_ENV), trusted)
	}
	if err != nil {
		return err
	}
	return errors.Join(
		os.Setenv("CEDANA_CHECKPOINT_SIGNING_KEY", signingKey),
		os.Setenv("CEDANA_CHECKPOINT_TRUSTED_KEYS", trustedKeys),
	)
}

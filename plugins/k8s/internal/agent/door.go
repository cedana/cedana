package agent

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/rs/zerolog/log"
)

// DOOR_TOKEN_PATH is where the door's token is kept on the host (mounted at /host).
const DOOR_TOKEN_PATH = "/host/run/cedana/door-token"

// DoorToken returns the door's token kept at path, making one when there is none. It is kept on
// the host, so it stays the same while the host is up: CSX, which runs on the host, is given it
// when it starts and must still get in after the helper restarts.
func DoorToken(path string) (string, error) {
	if raw, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(raw)) != "" {
		return strings.TrimSpace(string(raw)), nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	token := rand.Text()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(token), 0o600); err != nil {
		return "", err
	}
	return token, os.Rename(tmp, path)
}

// Door returns a handler that forwards every request to the spoke's door (its registry, storage and
// telemetry routes) at address, as this pod: what runs on the node (the daemon, plugin installs)
// can reach neither the cluster's DNS nor the pod's token. A request must carry token as its
// bearer token. The spoke must present a certificate signed by the CA in caPath, and is sent the
// pod's service account token in tokenPath.
func Door(address, caPath, tokenPath, token string) http.Handler {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "https", Host: address})
			r.Out.Header.Del("Authorization")
			// Read for each request, as the kubelet rotates it
			if podToken, err := os.ReadFile(tokenPath); err == nil {
				r.Out.Header.Set("Authorization", "Bearer "+string(podToken))
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Warn().Err(err).Str("path", r.URL.Path).Msg("request to the spoke's door failed")
			w.WriteHeader(http.StatusBadGateway)
		},
		Transport: &http.Transport{
			DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				// Read for each connection: the spoke publishes its CA after it starts, and may replace it.
				ca, err := os.ReadFile(caPath)
				if err != nil {
					return nil, fmt.Errorf("read the spoke's CA certificate: %w", err)
				}
				roots := x509.NewCertPool()
				if !roots.AppendCertsFromPEM(ca) {
					return nil, fmt.Errorf("no certificate in %s", caPath)
				}
				host, _, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				return (&tls.Dialer{Config: &tls.Config{RootCAs: roots, ServerName: host}}).DialContext(ctx, network, addr)
			},
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

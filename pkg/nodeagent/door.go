package nodeagent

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
	"time"

	"github.com/cedana/cedana/pkg/config"
	"github.com/rs/zerolog/log"
)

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

// DOOR_ENV is where SLURM's agent and a single machine's write the connection to the door they serve,
// for root alone: config.json, which every user can read, does not have it.
const DOOR_ENV = "/etc/cedana/door.env"

// DoorConnection is the connection the environment file at path (DOOR_ENV) gives; empty when there
// is none, or it can't be read.
func DoorConnection(path string) (c config.Connection) {
	raw, _ := os.ReadFile(path)
	for line := range strings.SplitSeq(string(raw), "\n") {
		switch name, value, _ := strings.Cut(line, "="); name {
		case "CEDANA_CONNECTION_URL":
			c.URL = value
		case "CEDANA_CONNECTION_AUTH_TOKEN":
			c.AuthToken = value
		}
	}
	return c
}

// Door returns a handler that forwards every request to the spoke's door (its registry, storage and
// telemetry routes) at address, as this node's agent: what runs on the node (the daemon, plugin
// installs) holds no credential of its own. A request must carry token as its bearer token. The
// spoke must present a certificate signed by the CA in caPath, and is sent the agent's credential,
// made for each request. refused, if not nil, is told of a credential the spoke refused, so that it
// is not made again from what it was made from.
func Door(address, caPath string, credential func() (string, error), refused func(credential string), token string) http.Handler {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "https", Host: address})
			r.Out.Header.Del("Authorization")
			if c, err := credential(); err == nil {
				r.Out.Header.Set("Authorization", "Bearer "+c)
			} else {
				log.Warn().Err(err).Msg("no credential for the spoke's door")
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusUnauthorized && refused != nil {
				refused(strings.TrimPrefix(resp.Request.Header.Get("Authorization"), "Bearer "))
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Warn().Err(err).Str("path", r.URL.Path).Msg("request to the spoke's door failed")
			w.WriteHeader(http.StatusBadGateway)
		},
		Transport: &http.Transport{
			// Everything on the node goes through here to the one spoke: keep connections for it.
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
			DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				roots, err := spokeRoots(caPath)
				if err != nil {
					return nil, err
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

// spokeRoots are the certificates the spoke's must be signed by, read from the CA at caPath each
// time: the spoke publishes its CA after it starts, and may replace it.
func spokeRoots(caPath string) (*x509.CertPool, error) {
	ca, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("read the spoke's CA certificate: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("no certificate in %s", caPath)
	}
	return roots, nil
}

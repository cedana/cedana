package helper

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

// Door returns a handler that forwards every request to the spoke's door (its registry, storage and
// telemetry routes) at address, as this node's helper: what runs on the node (the daemon, plugin
// installs) holds no credential of its own. Serve it on a socket (door.Listen): whoever may open that
// may use it. The spoke must present a certificate signed by the CA in caPath, and is sent the helper's credential,
// made for each request. refused, if not nil, is told of a credential the spoke refused, so that it
// is not made again from what it was made from.
func Door(address, caPath string, credential func() (string, error), refused func(credential string)) http.Handler {
	return &httputil.ReverseProxy{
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

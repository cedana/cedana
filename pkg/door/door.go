// Package door is how what runs on a node (the daemon, plugin installs, the engine of a SLURM job)
// reaches the cluster's spoke: a Unix socket the node's helper serves, at the config's door. Whoever
// may open the socket may use it, so there is no address to set and no token to keep: the node's is
// root's alone. On a machine that is in no cluster, and so has no door, plugins and cedana:// come
// from Cedana Cloud with the machine's login.
package door

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/login"
	"github.com/cedana/cedana/pkg/utils"
	"golang.org/x/sys/unix"
)

// URL is what a request to the door is made to, through Transport.
const URL = "http://" + host

const host = "door"

// NoLoginError is why a request was not made: there is neither a door nor a login.
type NoLoginError struct{ why error }

func (e *NoLoginError) Error() string {
	if utils.IsRootUser() {
		return "this machine is not logged in to Cedana: create a token in the Cedana UI (Settings, Clusters) and run sudo cedana login. (On a node of a cluster, its Cedana helper is not running.)"
	}
	return "run with sudo: only root may use this machine's login to Cedana"
}

func (e *NoLoginError) Unwrap() error { return e.why }

// Transport takes requests to URL to the socket at the config's door, and others where they say, such
// as a redirect to where a file is.
var Transport = &transport{&http.Transport{
	DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == host+":80" {
			network, address = "unix", config.Global.Door
		}
		return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, address)
	},
	Proxy: func(r *http.Request) (*url.URL, error) {
		if r.URL.Host == host {
			return nil, nil
		}
		return http.ProxyFromEnvironment(r)
	},
	MaxIdleConnsPerHost: 32,
	IdleConnTimeout:     90 * time.Second,
}}

type transport struct{ *http.Transport }

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != host || !fromCloud(req.URL.Path) {
		return t.Transport.RoundTrip(req)
	}
	_, missing := os.Stat(config.Global.Door)
	if !errors.Is(missing, fs.ErrNotExist) {
		return t.Transport.RoundTrip(req)
	}
	// RoundTrip closes the body, whatever happens
	fail := func(err error) (*http.Response, error) {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	if config.Global.Token == "" {
		return fail(&NoLoginError{missing})
	}
	cloud, err := url.Parse(config.Global.CloudURL)
	if err != nil {
		return fail(err)
	}
	credential, err := login.Get(req.Context())
	if err != nil {
		return fail(err)
	}
	// On a copy: a redirect to where a file is must not take the credential with it
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host, req.Host = cloud.Scheme, cloud.Host, ""
	req.Header.Set("Authorization", "Bearer "+credential.Token)
	return t.Transport.RoundTrip(req)
}

// fromCloud says whether the spoke only passes path on to Cedana Cloud. The rest, logs and traces,
// it keeps itself.
func fromCloud(path string) bool {
	return strings.HasPrefix(path, "/v1/registry/") || strings.HasPrefix(path, "/v1/storage/")
}

// Usable reports whether this process may use the door. Root may before there is one: the helper
// serves it once it is up, which can be after the daemon. A machine with a login is in no cluster,
// and waits for none.
func Usable() bool {
	err := unix.Access(config.Global.Door, unix.R_OK|unix.W_OK)
	return err == nil || errors.Is(err, unix.ENOENT) && os.Geteuid() == 0 && config.Global.Token == ""
}

// Listen makes a door at path that only this process's user can open, in place of one left there.
func Listen(path string) (net.Listener, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	// Made where nobody else can reach it, and moved once it is private.
	tmp, err := os.MkdirTemp(dir, ".door-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	socket := filepath.Join(tmp, "s")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	listener.SetUnlinkOnClose(false) // it is moved: a door made since may have its place
	if err = os.Chmod(socket, 0o600); err == nil {
		err = os.Rename(socket, path)
	}
	if err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

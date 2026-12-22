// Package door is how what runs on a node (the daemon, plugin installs, the engine of a SLURM job)
// reaches the cluster's spoke: a Unix socket the node's helper serves, at the config's door. Whoever
// may open the socket may use it, so there is no address to set and no token to keep: the node's is
// root's alone.
package door

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/cedana/cedana/pkg/config"
	"golang.org/x/sys/unix"
)

// URL is what a request to the door is made to, through Transport.
const URL = "http://" + host

const host = "door"

// Transport takes requests to URL to the socket at the config's door, and others where they say, such
// as a redirect to where a file is.
var Transport = &http.Transport{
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
}

// Usable reports whether this process may use the door. Root may before there is one: the helper
// serves it once it is up, which can be after the daemon.
func Usable() bool {
	err := unix.Access(config.Global.Door, unix.R_OK|unix.W_OK)
	return err == nil || errors.Is(err, unix.ENOENT) && os.Geteuid() == 0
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

package cmd

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"

	apiv1 "buf.build/gen/go/cedana/cedana/protocolbuffers/go/propagator/v1"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/script"
	"github.com/cedana/cedana/pkg/utils"
	k8scripts "github.com/cedana/cedana/plugins/k8s/scripts"
	"github.com/cedana/cedana/scripts"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/encoding/protojson"
)

// RELEASE_PATH keeps the release picked in the cluster that this node runs, as the spoke gave it.
// Without it the node runs the release its install names: the helper image's cedana and plugins
// at the chart's versions.
const RELEASE_PATH = "/host/var/lib/cedana/release.json"

// HOST_APP_PATH is cedana on the host, as the helper sees it.
const HOST_APP_PATH = "/host/usr/local/bin/cedana"

// NO_LOCAL_PLUGINS is a plugin search path with no plugins in it: a release installs every
// plugin from the registry, never the plugins image's.
const NO_LOCAL_PLUGINS = "/var/lib/cedana/no-local-plugins"

// releaseEnv names what the install scripts read a release from.
var releaseEnv = []string{
	"CEDANA_RELEASE", "CEDANA_PLUGINS_BUILDS", "CEDANA_PLUGINS_LOCAL_SEARCH_PATH",
	"CEDANA_PLUGINS_CRIU_VERSION", "CEDANA_PLUGINS_OCI_RUNTIME_VERSION", "CEDANA_PLUGINS_GPU_VERSION", "CEDANA_PLUGINS_STREAMER_VERSION",
}

// installEnv is the environment the helper started with: the release its install names.
var installEnv = func() map[string]*string {
	env := map[string]*string{}
	for _, name := range releaseEnv {
		if v, ok := os.LookupEnv(name); ok {
			env[name] = &v
		}
	}
	return env
}()

// keptRelease is the picked release this node runs, or nil for its install's own.
func keptRelease() *apiv1.ReleaseWork {
	raw, err := os.ReadFile(RELEASE_PATH)
	if err != nil {
		return nil
	}
	r := &apiv1.ReleaseWork{}
	if err := protojson.Unmarshal(raw, r); err != nil || r.GetVersion() == "" {
		log.Warn().Err(err).Str("path", RELEASE_PATH).Msg("the kept release is not readable: the install's own is used")
		return nil
	}
	return r
}

// useRelease sets the environment the install scripts read for r (nil for the install's own).
// A plugin the chart turned off (version none) stays off.
func useRelease(r *apiv1.ReleaseWork) error {
	env := map[string]*string{}
	for name, v := range installEnv {
		env[name] = v
	}
	if r != nil {
		set := func(name, v string) { env[name] = &v }
		version := func(component string) string {
			if v := r.GetComponents()[component]; v != "" {
				return v
			}
			return "latest"
		}
		set("CEDANA_RELEASE", r.GetVersion())
		set("CEDANA_PLUGINS_BUILDS", "release")
		set("CEDANA_PLUGINS_LOCAL_SEARCH_PATH", NO_LOCAL_PLUGINS)
		set("CEDANA_PLUGINS_CRIU_VERSION", version("criu"))
		set("CEDANA_PLUGINS_OCI_RUNTIME_VERSION", version("oci-runtime"))
		set("CEDANA_PLUGINS_STREAMER_VERSION", version("streamer"))
		if v := installEnv["CEDANA_PLUGINS_GPU_VERSION"]; v == nil || *v != "none" {
			set("CEDANA_PLUGINS_GPU_VERSION", version("gpu"))
		}
	}
	for _, name := range releaseEnv {
		var err error
		if v := env[name]; v != nil {
			err = os.Setenv(name, *v)
		} else {
			err = os.Unsetenv(name)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// installSteps put cedana and its plugins on the host, of the release useRelease set: the helper
// image's for the install's own, or for a picked release the registry's (fetchCedana put its
// cedana there first).
func installSteps() []string {
	return []string{k8scripts.Install, script.Chroot("/host", k8scripts.InstallPlugins)}
}

// fetchCedana puts a release's cedana on the host, from the registry through the spoke's door,
// once it is checked against the registry's checksum and runs.
func fetchCedana(ctx context.Context, version string) error {
	q := url.Values{"version": {version}, "build": {"release"}, "arch": {runtime.GOARCH}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, config.Global.Connection.URL+"/v1/registry/binaries/cedana/file?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+config.Global.Connection.AuthToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch cedana %s: %w", version, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("fetch cedana %s: %s: %s", version, resp.Status, body)
	}
	tmp := HOST_APP_PATH + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	_, err = io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("fetch cedana %s: %w", version, err)
	}
	if want := resp.Header.Get("X-Cedana-Checksum"); want != "" {
		if got, err := utils.FileCRC32Sum(tmp); err != nil || got != want {
			return fmt.Errorf("fetch cedana %s: checksum %s is not the registry's %s", version, got, want)
		}
	}
	if out, err := exec.CommandContext(ctx, "chroot", "/host", "/usr/local/bin/cedana.new", "version").CombinedOutput(); err != nil {
		return fmt.Errorf("cedana %s does not run on this node: %w: %s", version, err, out)
	}
	return os.Rename(tmp, HOST_APP_PATH)
}

// upgrade moves the node to r (empty version: the install's own) while it runs no Cedana
// workloads: the new files are put in place first, and the daemon restarted on them after, so it
// is down only for its restart. If that fails, the node goes back to the release it ran.
func upgrade(ctx context.Context, r *apiv1.ReleaseWork) error {
	if r.GetVersion() == "" {
		r = nil
	}
	ran := keptRelease()
	err := install(ctx, r)
	if err == nil {
		return nil
	}
	if back := install(ctx, ran); back != nil {
		log.Error().Err(back).Msg("the release the node ran could not be put back")
	}
	return err
}

func install(ctx context.Context, r *apiv1.ReleaseWork) error {
	if err := useRelease(r); err != nil {
		return err
	}
	if r != nil {
		if err := fetchCedana(ctx, r.GetVersion()); err != nil {
			return err
		}
	}
	steps := append(installSteps(), script.Chroot("/host", scripts.ResetService), script.Chroot("/host", scripts.InstallService))
	err := script.Run(log.With().Str("operation", "upgrade").Logger().Level(zerolog.DebugLevel).WithContext(ctx), steps...)
	if err != nil {
		return err
	}
	if r == nil {
		if err := os.Remove(RELEASE_PATH); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	raw, err := protojson.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.WriteFile(RELEASE_PATH+".tmp", raw, 0o644); err != nil {
		return err
	}
	return os.Rename(RELEASE_PATH+".tmp", RELEASE_PATH)
}

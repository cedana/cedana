package plugins

// Implements a plugin manager, that uses the Propagator service as a backend.
// Has embedded LocalManager, and only needs to override a few methods.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	propagatorsdk "github.com/cedana/cedana-propagator-sdk/go"
	v1 "github.com/cedana/cedana-propagator-sdk/go/v1"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/style"
	"github.com/microsoft/kiota-abstractions-go/serialization"
)

type httpStatusError struct {
	Binary     string
	StatusCode int
	Status     string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("Failed to download %s: %s", e.Binary, e.Status)
}

const (
	BINARY_PERMS       = 0o755
	LIBRARY_PERMS      = 0o644
	DOWNLOAD_DIR_PERMS = 0o755
)

type PropagatorManager struct {
	config.Connection
	client     *http.Client // only for binary downloads, which are streamed to disk
	propagator *v1.V1RequestBuilder

	compatibility string // used to fetch plugins compatible with this version
	builds        string // builds to look for (release, alpha)
	arch          string // architecture to look for (amd64, arm64)
	downloadDir   string
	*LocalManager
}

func NewPropagatorManager(connection config.Connection, compatibility string) *PropagatorManager {
	var downloadDir string
	downloadDir = filepath.Join(os.TempDir(), "cedana", "downloads")

	os.RemoveAll(downloadDir) // cleanup existing downloads
	os.MkdirAll(downloadDir, DOWNLOAD_DIR_PERMS)

	localManager := NewLocalManager()
	builds := config.Global.Plugins.Builds

	return &PropagatorManager{
		connection,
		&http.Client{},
		propagatorsdk.NewClient(connection.URL, connection.AuthToken).V1(),
		compatibility,
		builds,
		runtime.GOARCH,
		downloadDir,
		localManager,
	}
}

func (m *PropagatorManager) List(latest bool, filter ...string) ([]Plugin, error) {
	list, err := m.LocalManager.List(latest, filter...)
	if err != nil {
		return nil, err
	}

	if !latest {
		return list, nil
	}

	// Now fetch the latest versions from the propagator for only plugins
	// that were not available locally. We don't want to fetch anything
	// if the user is using locally built plugins.

	var names []string
	if len(filter) == 0 {
		for _, p := range list {
			if p.AvailableVersion != "local" {
				names = append(names, p.Name)
			}
		}
	} else {
		for _, name := range filter {
			if slices.ContainsFunc(list, func(p Plugin) bool {
				nameOnly := name
				if strings.Contains(name, "@") {
					nameOnly = strings.Split(name, "@")[0]
				}
				return p.Name == nameOnly && p.AvailableVersion != "local"
			}) {
				names = append(names, name)
			}
		}
	}

	if len(names) == 0 { // nothing to fetch
		return list, nil
	}

	namesParam := strings.Join(names, ",")
	requestConfiguration := &v1.PluginsRequestBuilderGetRequestConfiguration{
		QueryParameters: &v1.PluginsRequestBuilderGetQueryParameters{
			Names:         &namesParam,
			Build:         &m.builds,
			Compatibility: &m.compatibility,
			Arch:          &m.arch,
		},
	}

	res, err := m.propagator.Plugins().Get(context.Background(), requestConfiguration)
	if err != nil {
		fmt.Println(style.WarningColors.Sprintf("Using local list. Failed to connect to propagator registry: %v", err))
		return list, nil
	}

	onlineList := make([]Plugin, len(res))
	for i, model := range res {
		if err := fromModel(model, &onlineList[i]); err != nil {
			return nil, err
		}
	}

	// The registry omits plugins with no compatible version (previously
	// signaled with a 206 status, which the SDK does not expose).
	if len(onlineList) < len(names) {
		fmt.Println(style.WarningColors.Sprint("Some requested plugins have no compatible versions available in the registry or locally.\n"))
	}

	for i := range list {
		for j := range onlineList {
			if list[i].Name == onlineList[j].Name {
				list[i].AvailableVersion = onlineList[j].AvailableVersion
				list[i].Size = onlineList[j].Size
				list[i].PublishedAt = onlineList[j].PublishedAt

				switch list[i].Status {
				case INSTALLED, OUTDATED:
					if list[i].Checksum() != onlineList[j].Checksum() {
						list[i].Status = OUTDATED
					} else {
						list[i].Status = INSTALLED
					}
				case UNKNOWN:
					list[i].Status = AVAILABLE
				}
			}
		}
	}

	return list, nil
}

func (m *PropagatorManager) Install(names []string) (chan int, chan string, chan error) {
	installed := make(chan int)
	errs := make(chan error)
	msgs := make(chan string)

	list, err := m.List(true, names...)
	if err != nil {
		errs <- fmt.Errorf("Failed to list plugins: %w", err)
		return installed, msgs, errs
	}

	availableSet := make(map[string]*Plugin)
	for _, plugin := range list {
		if plugin.Status != UNKNOWN {
			availableSet[plugin.Name] = &plugin
		}
	}

	installList := make([]string, 0, len(names))

	wg := sync.WaitGroup{}

	go func() {
		defer close(installed)
		defer close(msgs)
		defer close(errs)

		var failedMu sync.Mutex
		failedPlugins := map[string]bool{}

		for _, name := range names {
			name := strings.Split(name, "@")[0]

			if _, ok := availableSet[name]; !ok {
				errs <- fmt.Errorf("Plugin %s is not available", name)
				continue
			}

			if availableSet[name].Status == INSTALLED {
				msgs <- fmt.Sprintf("Plugin %s is already installed", name)
				continue
			}

			installList = append(installList, name)

			// If locally built plugins are available, skip downloading
			if availableSet[name].AvailableVersion == "local" {
				continue
			}

			wg.Go(func() {
				plugin := availableSet[name]

				msgs <- fmt.Sprintf("Downloading plugin %s (%s)...", name, plugin.AvailableVersion)
				type item struct {
					bin   Binary
					perms os.FileMode
				}
				var required []item
				optGroups := map[string][]item{}
				for _, b := range plugin.Binaries {
					if b.OptionalGroup != "" {
						optGroups[b.OptionalGroup] = append(optGroups[b.OptionalGroup], item{b, BINARY_PERMS})
					} else {
						required = append(required, item{b, BINARY_PERMS})
					}
				}
				for _, l := range plugin.Libraries {
					if l.OptionalGroup != "" {
						optGroups[l.OptionalGroup] = append(optGroups[l.OptionalGroup], item{l, LIBRARY_PERMS})
					} else {
						required = append(required, item{l, LIBRARY_PERMS})
					}
				}

				for _, it := range required {
					if err := m.downloadBinary(it.bin.Name, plugin.AvailableVersion, m.arch, m.builds, it.perms); err != nil {
						msgs <- err.Error()
						msgs <- fmt.Sprintf("Will try a local version of %s if available", name)
						return
					}
				}

				// Download each optional group all-or-none: all 200 -> keep all;
				// all 404 -> legacy release without group (skip cleanly);
				// partial/mixed -> remove partial downloads and abort this plugin.
				for grp, items := range optGroups {
					var downloaded []string
					notFoundCount := 0
					var firstErr error
					for _, it := range items {
						err := m.downloadBinary(it.bin.Name, plugin.AvailableVersion, m.arch, m.builds, it.perms)
						if err == nil {
							downloaded = append(downloaded, filepath.Join(m.downloadDir, it.bin.Name))
							continue
						}
						var hse *httpStatusError
						if errors.As(err, &hse) && hse.StatusCode == http.StatusNotFound {
							notFoundCount++
							if firstErr == nil {
								firstErr = err
							}
							continue
						}
						if firstErr == nil {
							firstErr = err
						}
					}
					if len(downloaded) == len(items) {
						continue
					}
					if notFoundCount == len(items) && len(downloaded) == 0 {
						msgs <- fmt.Sprintf("Optional group %q not published for %s (%s); skipping", grp, name, plugin.AvailableVersion)
						continue
					}
					for _, p := range downloaded {
						_ = os.Remove(p)
					}
					failedMu.Lock()
					failedPlugins[name] = true
					failedMu.Unlock()
					errs <- fmt.Errorf("Plugin %s optional group %q partially available (%d/%d downloaded): %w", name, grp, len(downloaded), len(items), firstErr)
					return
				}
				msgs <- fmt.Sprintf("Downloaded plugin %s (%s)", name, plugin.AvailableVersion)
			})
		}

		wg.Wait()

		filteredInstall := make([]string, 0, len(installList))
		for _, n := range installList {
			if !failedPlugins[n] {
				filteredInstall = append(filteredInstall, n)
			}
		}
		if len(filteredInstall) == 0 {
			return
		}

		// Now call the local manager to install the plugins. Update its search path
		// so it can find the downloaded plugins (downloadDir first so downloaded
		// files take precedence over stale working-directory files).
		m.LocalManager.searchPath = fmt.Sprintf("%s:%s", m.downloadDir, m.LocalManager.searchPath)
		i, a, e := m.LocalManager.Install(filteredInstall)
		for {
			select {
			case val, ok := <-i:
				if !ok {
					i = nil
					break
				}
				installed <- val
			case val, ok := <-a:
				if !ok {
					a = nil
					break
				}
				msgs <- val
			case val, ok := <-e:
				if !ok {
					e = nil
					break
				}
				errs <- val
			}
			if i == nil && a == nil && e == nil {
				break
			}
		}
	}()

	return installed, msgs, errs
}

////////////////////////
//// Helper Methods ////
////////////////////////

// downloadBinary uses a raw HTTP client instead of the SDK, as the endpoint
// redirects to a presigned S3 URL and the binary must be streamed to disk.
func (m *PropagatorManager) downloadBinary(binary string, version string, arch string, build string, perms os.FileMode) error {
	if version == "" {
		version = "latest"
	}

	url := fmt.Sprintf("%s/plugins/download/%s?version=%s&arch=%s&build=%s", m.URL, binary, version, arch, build)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("Failed to build request for %s: %v", binary, err)
	}
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", m.AuthToken))

	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("Failed to download %s: %v", binary, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return &httpStatusError{Binary: binary, StatusCode: resp.StatusCode, Status: resp.Status}
	}

	// Save the file atomically to the download directory
	path := filepath.Join(m.downloadDir, binary)
	tmpPath := path + ".part"
	file, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perms)
	if err != nil {
		return fmt.Errorf("Failed to save %s: %v", binary, err)
	}
	if _, err := io.Copy(file, resp.Body); err != nil {
		file.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("Failed to save %s: %v", binary, err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("Failed to save %s: %v", binary, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("Failed to finalize %s: %v", binary, err)
	}

	return nil
}

// fromModel converts an SDK model back into a JSON-deserializable value.
func fromModel(model serialization.Parsable, out any) error {
	data, err := serialization.Serialize("application/json", model)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

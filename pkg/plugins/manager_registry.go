package plugins

// Implements a plugin manager, that uses the Cedana registry as a backend, through the node's door or with the machine's login.
// Has embedded LocalManager, and only needs to override a few methods.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/door"
	"github.com/cedana/cedana/pkg/style"
	"github.com/cedana/cedana/pkg/utils"
)

const (
	BINARY_PERMS  = 0o755
	LIBRARY_PERMS = 0o644
)

type RegistryManager struct {
	// Exact has Install fail for a plugin it can't bring to the version asked for (the registry
	// can't be reached, or doesn't have it), rather than keep the installed one.
	Exact bool

	client *http.Client

	release     string                    // this cedana version: the registry lists what works with it
	builds      string                    // builds to look for (release, alpha)
	arch        string                    // architecture to look for (amd64, arm64)
	downloadDir string                    // of the install that is running
	files       map[string]registryBinary // as last listed by the registry, by file name
	listed      map[string]bool           // plugins the registry has every file of, as of that list
	refused     map[string]bool           // plugins the organization is not entitled to, as of that list; nil when the registry did not say
	*LocalManager
}

// A file (binary or library) of a plugin, as the registry lists it
type registryBinary struct {
	Name        string    `json:"name"`
	Version     string    `json:"version"`
	Size        int64     `json:"size,string"`
	PublishedAt time.Time `json:"publishedAt"`
	Checksum    string    `json:"checksum"` // CRC32
}

func NewRegistryManager(release string) *RegistryManager {
	localManager := NewLocalManager()
	builds := config.Global.Plugins.Builds

	return &RegistryManager{
		client:       &http.Client{Transport: door.Transport},
		release:      release,
		builds:       builds,
		arch:         runtime.GOARCH,
		LocalManager: localManager,
	}
}

func (m *RegistryManager) List(latest bool, filter ...string) ([]Plugin, error) {
	list, err := m.LocalManager.List(latest, filter...)
	if err != nil {
		return nil, err
	}

	if !latest {
		return list, nil
	}

	// Now fetch the latest versions from the registry for only plugins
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

	// The registry lists files, not plugins: ask for every file of each plugin
	query := url.Values{"release": {m.release}, "arch": {m.arch}, "build": {m.builds}}
	wanted := make(map[string]bool)
	for _, name := range names {
		name, version, _ := strings.Cut(name, "@")
		wanted[name] = true
		if version == "latest" {
			version = ""
		}
		for i := range list {
			if list[i].Name != name {
				continue
			}
			for _, file := range append(list[i].Libraries, list[i].Binaries...) {
				if version != "" {
					query.Add("names", file.Name+"@"+version)
				} else {
					query.Add("names", file.Name)
				}
			}
		}
	}

	var res struct {
		Binaries []registryBinary `json:"binaries"`
	}
	resp, err := m.get("/v1/registry/binaries?" + query.Encode())
	m.refused, m.listed = make(map[string]bool), make(map[string]bool)
	var refusal *registryError
	if errors.As(err, &refusal) && len(refusal.notEntitled()) > 0 {
		// The registry refuses the whole list for a file the organization is not entitled to: ask
		// again without the plugins such files are of.
		files := refusal.notEntitled()
		for _, p := range list {
			if wanted[p.Name] && slices.ContainsFunc(append(p.Libraries, p.Binaries...), func(b Binary) bool { return slices.Contains(files, b.Name) }) {
				m.refused[p.Name] = true
				delete(wanted, p.Name)
				for _, file := range append(p.Libraries, p.Binaries...) {
					files = append(files, file.Name)
				}
			}
		}
		query["names"] = slices.DeleteFunc(query["names"], func(asked string) bool {
			name, _, _ := strings.Cut(asked, "@")
			return slices.Contains(files, name)
		})
		if len(query["names"]) == 0 {
			return list, nil
		}
		resp, err = m.get("/v1/registry/binaries?" + query.Encode())
	}
	if err == nil {
		err = json.NewDecoder(resp.Body).Decode(&res)
		resp.Body.Close()
	}
	if err != nil {
		if len(m.refused) == 0 {
			m.refused = nil
		}
		fmt.Println(style.WarningColors.Sprintf("Using local list: %v", reason(err)))
		return list, nil
	}

	m.files = make(map[string]registryBinary)
	for _, file := range res.Binaries {
		m.files[file.Name] = file
	}

	missing := false
	for i := range list {
		if !wanted[list[i].Name] {
			continue
		}

		// Available only if the registry has every file. Its checksums are joined in the
		// order Checksum() joins the installed files', so the two compare.
		var online Plugin
		var checksum strings.Builder
		complete := true
		for _, file := range append(list[i].Libraries, list[i].Binaries...) {
			f, ok := m.files[file.Name]
			if !ok {
				complete = false
				break
			}
			if online.AvailableVersion == "" {
				online.AvailableVersion = f.Version
			}
			if online.PublishedAt.IsZero() {
				online.PublishedAt = f.PublishedAt
			}
			online.Size += f.Size
			checksum.WriteString(f.Checksum)
		}
		if !complete {
			missing = true
			continue
		}

		m.listed[list[i].Name] = true
		list[i].AvailableVersion = online.AvailableVersion
		list[i].Size = online.Size
		list[i].PublishedAt = online.PublishedAt

		switch list[i].Status {
		case INSTALLED, OUTDATED:
			if list[i].Checksum() != checksum.String() {
				list[i].Status = OUTDATED
			} else {
				list[i].Status = INSTALLED
			}
		case UNKNOWN:
			list[i].Status = AVAILABLE
		}
	}

	if missing {
		fmt.Println(style.WarningColors.Sprint("Some requested plugins have no compatible versions available in the registry or locally.\n"))
	}

	return list, nil
}

func (m *RegistryManager) Install(names []string) (chan int, chan string, chan error) {
	installed := make(chan int)
	errs := make(chan error)
	msgs := make(chan string)

	list, err := m.List(true, names...)
	if err != nil {
		errs <- fmt.Errorf("failed to list plugins: %w", err)
		return installed, msgs, errs
	}

	availableSet := make(map[string]*Plugin)
	for _, plugin := range list {
		if plugin.Status != UNKNOWN {
			availableSet[plugin.Name] = &plugin
		}
	}

	installList := make([]string, 0, len(names))
	asked := make([]string, 0, len(names))
	for _, name := range names {
		name, _, _ = strings.Cut(name, "@")
		asked = append(asked, name)
	}
	if m.refused != nil {
		noteNotEntitled(asked, m.refused)
	}

	wg := sync.WaitGroup{}
	var failures sync.Map // the plugins an exact install could not download

	go func() {
		defer close(installed)
		defer close(msgs)
		defer close(errs)

		// SECURITY: this install's own, which only its user can open: what is in it is installed
		dir, err := os.MkdirTemp("", "cedana-downloads-")
		if err != nil {
			errs <- fmt.Errorf("failed to make a directory to download to: %w", err)
			return
		}
		defer os.RemoveAll(dir)
		m.downloadDir = dir

		for _, name := range asked {
			if m.refused[name] {
				errs <- &NotEntitledError{name}
				continue
			}

			if _, ok := availableSet[name]; !ok {
				errs <- fmt.Errorf("Plugin %s is not available", name)
				continue
			}

			if m.Exact && !m.listed[name] && availableSet[name].AvailableVersion != "local" {
				errs <- fmt.Errorf("Plugin %s was not installed: the registry did not offer the version asked for", name)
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
				failed := func(err error) {
					if m.Exact {
						failures.Store(name, true)
						errs <- err
						return
					}
					msgs <- err.Error()
					msgs <- fmt.Sprintf("Will try a local version of %s if available", name)
				}

				msgs <- fmt.Sprintf("Downloading plugin %s (%s)...", name, plugin.AvailableVersion)
				for _, binary := range plugin.Binaries {
					err := m.downloadBinary(binary.Name, BINARY_PERMS)
					if err != nil {
						failed(err)
						return
					}
				}

				for _, library := range plugin.Libraries {
					err := m.downloadBinary(library.Name, LIBRARY_PERMS)
					if err != nil {
						failed(err)
						return
					}
				}
				msgs <- fmt.Sprintf("Downloaded plugin %s (%s)", name, plugin.AvailableVersion)
			})
		}

		wg.Wait()
		installList = slices.DeleteFunc(installList, func(name string) bool {
			_, failed := failures.Load(name)
			return failed
		})

		// Now call the local manager to install the plugins. Update its search path
		// so it can find the downloaded plugins.
		local := *m.LocalManager
		local.searchPath += ":" + dir
		i, a, e := local.Install(installList)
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

func (m *RegistryManager) Remove(names []string) (chan int, chan string, chan error) {
	noteNotEntitled(names, nil)
	return m.LocalManager.Remove(names)
}

////////////////////////
//// Helper Methods ////
////////////////////////

// reason is why the registry could not be asked, without the request it was asked with
func reason(err error) error {
	if failed := (*url.Error)(nil); errors.As(err, &failed) {
		return failed.Err
	}
	return err
}

// get requests path from the registry, and returns the response when it is a 200
func (m *RegistryManager) get(path string) (*http.Response, error) {
	resp, err := m.client.Get(door.URL + path)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		resp.Body.Close()
		return nil, &registryError{resp.Status, body}
	}
	return resp, nil
}

// downloadBinary saves a file the registry listed to the download directory, and checks
// it against the checksum it was listed with.
func (m *RegistryManager) downloadBinary(binary string, perms os.FileMode) (err error) {
	listed := m.files[binary]
	query := url.Values{"release": {m.release}, "arch": {m.arch}, "build": {m.builds}}
	if listed.Version != "" {
		query.Set("version", listed.Version)
	}

	resp, err := m.get("/v1/registry/binaries/" + url.PathEscape(binary) + "/file?" + query.Encode())
	if err != nil {
		return fmt.Errorf("failed to download %s: %v", binary, err)
	}
	defer resp.Body.Close()

	// Save the file to the download directory
	path := filepath.Join(m.downloadDir, binary)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, perms)
	if err != nil {
		return fmt.Errorf("failed to save %s: %v", binary, err)
	}
	defer file.Close()
	defer func() {
		if err != nil {
			os.Remove(path) // or an install would find it
		}
	}()

	if _, err := io.Copy(file, resp.Body); err != nil {
		return fmt.Errorf("failed to save %s: %v", binary, err)
	}

	if listed.Checksum != "" {
		if sum, err := utils.FileCRC32Sum(path); err != nil || sum != listed.Checksum {
			return fmt.Errorf("failed to download %s: checksum %s is not the registry's %s", binary, sum, listed.Checksum)
		}
	}

	return nil
}

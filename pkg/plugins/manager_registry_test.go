package plugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cedana/cedana/pkg/door/doortest"
	"github.com/cedana/cedana/pkg/utils"
)

// The content of a file the registry refuses the organization
const notEntitled = "not entitled"

// A registry serving files (name -> content) at version v1.0.0. The checksum it lists for
// a file is of listed[name] when set, so a download can be made to differ from its listing.
func testRegistry(t *testing.T, files, listed map[string]string, names *[]string) *RegistryManager {
	t.Helper()
	checksum := func(content string) string {
		path := filepath.Join(t.TempDir(), "file")
		os.WriteFile(path, []byte(content), 0o644)
		sum, _ := utils.FileCRC32Sum(path)
		return sum
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/registry/binaries", func(w http.ResponseWriter, r *http.Request) {
		*names = r.URL.Query()["names"]
		var refused []string
		for _, name := range *names {
			if name, _, _ = strings.Cut(name, "@"); files[name] == notEntitled {
				refused = append(refused, name)
			}
		}
		if len(refused) > 0 { // as Cedana Cloud does: the whole list, for all the files it refuses
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]any{"code": 7, "message": "your organization is not entitled to " + strings.Join(refused, ", "), "details": []any{
				map[string]any{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "NOT_ENTITLED", "domain": "cedana.ai", "metadata": map[string]string{"names": strings.Join(refused, ",")}},
			}})
			return
		}
		binaries := []map[string]string{}
		for _, name := range *names {
			name, _, _ = strings.Cut(name, "@")
			content, ok := files[name]
			if !ok {
				continue
			}
			if l, ok := listed[name]; ok {
				content = l
			}
			binaries = append(binaries, map[string]string{
				"name": name, "version": "v1.0.0", "size": fmt.Sprint(len(content)),
				"publishedAt": "2026-01-02T03:04:05Z", "checksum": checksum(content),
			})
		}
		json.NewEncoder(w).Encode(map[string]any{"binaries": binaries})
	})
	mux.HandleFunc("/v1/registry/binaries/{name}/file", func(w http.ResponseWriter, r *http.Request) {
		content, ok := files[r.PathValue("name")]
		if !ok || r.URL.Query().Get("version") != "v1.0.0" {
			http.NotFound(w, r)
			return
		}
		if strings.HasPrefix(content, "cut short") {
			w.Header().Set("Content-Length", "1000")
		}
		w.Write([]byte(content))
	})
	doortest.Serve(t, mux)

	noted := notEntitledPath
	t.Cleanup(func() { notEntitledPath = noted })
	notEntitledPath = filepath.Join(t.TempDir(), "plugins-not-entitled")
	libDir, binDir := LibDir, BinDir
	t.Cleanup(func() { LibDir, BinDir = libDir, binDir })
	LibDir, BinDir = t.TempDir(), t.TempDir()

	t.Setenv("TMPDIR", t.TempDir()) // of its downloads
	return NewRegistryManager("v0.9.0")
}

func find(t *testing.T, list []Plugin, name string) Plugin {
	t.Helper()
	for _, p := range list {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("no plugin %s listed", name)
	return Plugin{}
}

func install(m *RegistryManager, names ...string) (installed int, errs []error) {
	i, msgs, e := m.Install(names)
	for i != nil || msgs != nil || e != nil {
		select {
		case _, ok := <-i:
			if !ok {
				i = nil
			} else {
				installed++
			}
		case _, ok := <-msgs:
			if !ok {
				msgs = nil
			}
		case err, ok := <-e:
			if !ok {
				e = nil
			} else {
				errs = append(errs, err)
			}
		}
	}
	return installed, errs
}

// A plugin is available only when the registry has every one of its files, and is
// outdated when an installed file differs from the registry's
func TestRegistryManagerList(t *testing.T) {
	var names []string
	m := testRegistry(t, map[string]string{
		"libcedana-gpu.so":      "gpu library",
		"cedana-gpu-controller": "gpu controller",
		"cedana-slurm":          "slurm, without the rest of slurm/wlm",
	}, nil, &names)

	list, err := m.List(true, "gpu@v1.0.0", "slurm/wlm@latest")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"libcedana-gpu.so@v1.0.0", "cedana-gpu-controller@v1.0.0", "spank_cedana.so", "cedana-slurm", "cedana-slurm-task"}
	if !slices.Equal(names, want) {
		t.Errorf("asked the registry for %v, want %v", names, want)
	}
	gpu := find(t, list, "gpu")
	if gpu.Status != AVAILABLE || gpu.AvailableVersion != "v1.0.0" || gpu.Size != int64(len("gpu library")+len("gpu controller")) || gpu.PublishedAt.IsZero() {
		t.Errorf("gpu = %+v, want available at v1.0.0 with the size of both files", gpu)
	}
	if wlm := find(t, list, "slurm/wlm"); wlm.Status != UNKNOWN || wlm.AvailableVersion != "" {
		t.Errorf("slurm/wlm = %+v, want unknown: the registry lacks two of its files", wlm)
	}

	os.WriteFile(filepath.Join(LibDir, "libcedana-gpu.so"), []byte("gpu library"), 0o644)
	os.WriteFile(filepath.Join(BinDir, "cedana-gpu-controller"), []byte("gpu controller"), 0o755)
	if list, _ = m.List(true, "gpu"); find(t, list, "gpu").Status != INSTALLED {
		t.Errorf("gpu = %s with the registry's files installed, want installed", find(t, list, "gpu").Status)
	}
	os.WriteFile(filepath.Join(BinDir, "cedana-gpu-controller"), []byte("old controller"), 0o755)
	if list, _ = m.List(true, "gpu"); find(t, list, "gpu").Status != OUTDATED {
		t.Errorf("gpu = %s with an older controller installed, want outdated", find(t, list, "gpu").Status)
	}
}

func TestRegistryManagerInstall(t *testing.T) {
	var names []string
	m := testRegistry(t, map[string]string{
		"libcedana-gpu.so":      "gpu library",
		"cedana-gpu-controller": "gpu controller",
	}, nil, &names)

	if installed, errs := install(m, "gpu", "streamer"); installed != 1 || len(errs) != 1 {
		t.Fatalf("installed %d with errors %v, want gpu installed and streamer not available", installed, errs)
	}
	if content, _ := os.ReadFile(filepath.Join(BinDir, "cedana-gpu-controller")); string(content) != "gpu controller" {
		t.Errorf("installed controller is %q", content)
	}
	for _, dir := range []string{os.TempDir(), BinDir, LibDir} {
		left, _ := os.ReadDir(dir)
		if len(left) != map[string]int{BinDir: 1, LibDir: 1}[dir] {
			t.Errorf("left in %s: %v", dir, left)
		}
	}
}

// A file that isn't the one the registry listed is not installed
func TestRegistryManagerInstallChecksum(t *testing.T) {
	var names []string
	m := testRegistry(t,
		map[string]string{"cedana-image-streamer": "tampered"},
		map[string]string{"cedana-image-streamer": "streamer"}, &names)

	if installed, errs := install(m, "streamer"); installed != 0 || len(errs) != 1 {
		t.Errorf("installed %d with errors %v, want the streamer refused", installed, errs)
	}
	if _, err := os.Stat(filepath.Join(BinDir, "cedana-image-streamer")); err == nil {
		t.Error("a file with the wrong checksum was installed")
	}
}

// A plugin the organization is not entitled to is left out of an install, which goes on with the
// others, and noted until an install is given it. Any other plugin that is missing still fails.
func TestRegistryManagerNotEntitled(t *testing.T) {
	files := map[string]string{
		"libcedana-gpu.so": notEntitled, "cedana-gpu-controller": notEntitled,
		"libcedana-runc.so": "runc", "criu": "criu",
	}
	var names []string
	m := testRegistry(t, files, nil, &names)

	installed, errs := install(m, "criu@v1.0.0", "gpu@v1.0.0", "runc@latest", "streamer")
	if installed != 2 || len(errs) != 2 {
		t.Fatalf("installed %d, errors %v; want criu and runc, and an error for gpu and streamer each", installed, errs)
	}
	var left *NotEntitledError
	if !errors.As(errs[0], &left) || left.Plugin != "gpu" || errors.As(errs[1], &left) || !strings.Contains(errs[1].Error(), "streamer is not available") {
		t.Errorf("errors = %v", errs)
	}
	if got := NotEntitled(); !slices.Equal(got, []string{"gpu"}) {
		t.Errorf("noted as left out: %v", got)
	}
	client := m.client
	m.client = &http.Client{Transport: unreachable{}}
	install(m, "gpu@v1.0.0")
	if got := NotEntitled(); !slices.Equal(got, []string{"gpu"}) {
		t.Errorf("noted as left out once the registry was not reached: %v", got)
	}
	m.client = client
	if list, err := m.List(true); err != nil || find(t, list, "criu").AvailableVersion == "" || find(t, list, "gpu").AvailableVersion != "" {
		t.Errorf("a list of everything lacks what the registry offers, or has what it refuses: %v %v", list, err)
	}

	// Entitled since
	files["libcedana-gpu.so"], files["cedana-gpu-controller"] = "gpu library", "gpu controller"
	if installed, errs := install(m, "gpu@v1.0.0"); installed != 1 || len(errs) != 0 {
		t.Errorf("installed %d, errors %v", installed, errs)
	}
	if got := NotEntitled(); len(got) != 0 {
		t.Errorf("still noted as left out: %v", got)
	}
}

// An exact install never passes for a plugin that is still at another version
func TestRegistryManagerInstallExact(t *testing.T) {
	files := map[string]string{"cedana-image-streamer": "streamer", "criu": "criu"}
	listed := map[string]string{}
	var names []string
	m := testRegistry(t, files, listed, &names)
	os.WriteFile(filepath.Join(BinDir, "cedana-image-streamer"), []byte("old streamer"), 0o755)
	os.WriteFile(filepath.Join(BinDir, "criu"), []byte("criu"), 0o755)

	for _, exact := range []bool{false, true} {
		m.Exact = exact
		want := 0
		if exact {
			want = 1
		}
		listed["cedana-image-streamer"] = "new streamer" // which the download is not
		if _, errs := install(m, "criu@v1.0.0", "streamer@v1.0.0"); len(errs) != want {
			t.Errorf("exact %v, a failed download: %v", exact, errs)
		}
		files["cedana-image-streamer"] = "cut short"
		installed, errs := install(m, "criu@v1.0.0", "streamer@v1.0.0")
		if got, _ := os.ReadFile(filepath.Join(BinDir, "cedana-image-streamer")); len(errs) != want || string(got) != "old streamer" || exact && installed != 0 {
			t.Errorf("exact %v, a download cut short: %v, installed %d, the file has %q", exact, errs, installed, got)
		}
		delete(files, "cedana-image-streamer")
		if _, errs := install(m, "criu@v1.0.0", "streamer@v1.0.0"); len(errs) != want {
			t.Errorf("exact %v, a version the registry lacks: %v", exact, errs)
		}
		files["cedana-image-streamer"] = "streamer"
	}

	m.client = &http.Client{Transport: unreachable{}}
	if _, errs := install(m, "criu@v1.0.0", "streamer@v1.0.0"); len(errs) != 2 {
		t.Errorf("no registry: %v", errs)
	}
}

type unreachable struct{}

func (unreachable) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unreachable")
}

package manifest

import (
	"context"
	"runtime"
	"testing"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/internal/cedana/filesystem"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/cedana/cedana/pkg/version"
)

func TestWriteThenRead(t *testing.T) {
	ctx := context.Background()
	storage := &filesystem.Storage{}
	dump := t.TempDir() + "/job.tar.lz4"

	if _, err := Read(ctx, storage, dump); err == nil {
		t.Fatal("read a manifest that was never written")
	}

	req := &daemon.DumpReq{Name: "job", Type: "runc", Labels: map[string]string{"cedana.ai/checkpoint": "c1"}}
	resp := &daemon.DumpResp{Checksum: "sha256:ab", State: &daemon.ProcessState{GPUEnabled: true}}
	installed := []plugins.Plugin{
		{Name: "runc", Version: "v1.2.3", Status: plugins.INSTALLED},
		{Name: "gpu", Version: "v9", Status: plugins.AVAILABLE},
	}
	if err := Write(ctx, storage, New(req, resp, dump, 42, installed)); err != nil {
		t.Fatal(err)
	}

	m, err := Read(ctx, storage, dump+"/")
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != Version || m.Name != "job" || m.Path != dump || m.Size != 42 || !m.GPU || m.Checksum != "sha256:ab" {
		t.Errorf("manifest = %v", m)
	}
	if m.Labels["cedana.ai/checkpoint"] != "c1" {
		t.Errorf("labels = %v", m.Labels)
	}
	if got := m.Writer.Plugins; len(got) != 1 || got["runc"] != "v1.2.3" {
		t.Errorf("plugins = %v, want only the installed one", got)
	}
	if m.Writer.Arch != runtime.GOARCH || m.Writer.Kernel == "" {
		t.Errorf("writer = %v", m.Writer)
	}
	if reasons := Check(m); len(reasons) != 0 {
		t.Errorf("a dump just written cannot be restored: %v", reasons)
	}
}

func TestCheck(t *testing.T) {
	defer func(v, o string) { version.Version, version.OldestRestorable = v, o }(version.Version, version.OldestRestorable)
	version.Version, version.OldestRestorable = "v0.9.260", "v0.9.255"

	ok := func() *daemon.Manifest {
		return &daemon.Manifest{Version: Version, Writer: &daemon.Writer{Cedana: "v0.9.257", Arch: runtime.GOARCH}}
	}
	cases := []struct {
		name    string
		change  func(*daemon.Manifest)
		reasons int
	}{
		{"current", func(*daemon.Manifest) {}, 0},
		{"oldest release kept", func(m *daemon.Manifest) { m.Writer.Cedana = "v0.9.255" }, 0},
		{"build after the oldest release", func(m *daemon.Manifest) { m.Writer.Cedana = "v0.9.255-3-gabc" }, 0},
		{"not a release", func(m *daemon.Manifest) { m.Writer.Cedana = "dev" }, 0},
		{"release too old", func(m *daemon.Manifest) { m.Writer.Cedana = "v0.9.254" }, 1},
		{"older minor", func(m *daemon.Manifest) { m.Writer.Cedana = "v0.8.999" }, 1},
		{"newer manifest", func(m *daemon.Manifest) { m.Version = Version + 1 }, 1},
		{"no manifest version", func(m *daemon.Manifest) { m.Version = 0 }, 1},
		{"other arch", func(m *daemon.Manifest) { m.Writer.Arch = "other" }, 1},
		{"old and other arch", func(m *daemon.Manifest) { m.Writer.Arch, m.Writer.Cedana = "other", "v0.1.0" }, 2},
	}
	for _, c := range cases {
		m := ok()
		c.change(m)
		if got := Check(m); len(got) != c.reasons {
			t.Errorf("%s: reasons = %v, want %d", c.name, got, c.reasons)
		}
	}
}

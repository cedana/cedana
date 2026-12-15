package manifest

import (
	"context"
	"strings"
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
	plugins := 0
	for name := range m.Facts {
		if strings.HasPrefix(name, "plugin.") {
			plugins++
		}
	}
	if plugins != 1 || m.Facts[FactPlugin("runc")].GetValues()[0] != "v1.2.3" || m.Facts[FactArch] == nil || m.Facts[FactKernel] == nil {
		t.Errorf("facts = %v, want the machine's and only the installed plugin", m.Facts)
	}
	if blocks, warnings := Check(m, Facts(nil)); len(blocks)+len(warnings) != 0 {
		t.Errorf("a dump just written cannot be restored here: %v %v", blocks, warnings)
	}
}

func TestCheck(t *testing.T) {
	defer func(v, o string) { version.Version, version.OldestRestorable = v, o }(version.Version, version.OldestRestorable)
	version.Version, version.OldestRestorable = "v0.9.260", "v0.9.255"

	fact := func(v ...string) *daemon.Fact { return &daemon.Fact{Values: v} }
	machine := map[string]*daemon.Fact{
		FactCedana: fact("v0.9.260"), FactArch: fact("amd64"), FactKernel: fact("6.8.0-1018-aws"),
		FactPlugin("criu"): fact("v4.1.2"), FactGPUDriver: fact("570.86.15"), FactCUDA: fact("12.8", "13.2"),
	}
	cases := []struct {
		name             string
		version          uint32
		dump             map[string]*daemon.Fact
		blocks, warnings int
	}{
		{"same machine", Version, machine, 0, 0},
		{"oldest release kept", Version, map[string]*daemon.Fact{FactCedana: fact("v0.9.255")}, 0, 0},
		{"build after the oldest release", Version, map[string]*daemon.Fact{FactCedana: fact("v0.9.255-3-gabc")}, 0, 0},
		{"not a release", Version, map[string]*daemon.Fact{FactCedana: fact("dev")}, 0, 0},
		{"release too old", Version, map[string]*daemon.Fact{FactCedana: fact("v0.9.254")}, 1, 0},
		{"newer manifest", Version + 1, nil, 1, 0},
		{"no manifest version", 0, nil, 1, 0},
		{"other arch", Version, map[string]*daemon.Fact{FactArch: fact("arm64")}, 1, 0},
		{"old and other arch", Version, map[string]*daemon.Fact{FactArch: fact("arm64"), FactCedana: fact("v0.1.0")}, 2, 0},
		{"newer cedana, plugin and kernel only warn", Version, map[string]*daemon.Fact{
			FactCedana: fact("v0.9.261"), FactPlugin("criu"): fact("v4.2.0"), FactKernel: fact("6.11.0"),
		}, 0, 3},
		{"older plugin and kernel are fine", Version, map[string]*daemon.Fact{FactPlugin("criu"): fact("v4.0.0"), FactKernel: fact("5.15.0")}, 0, 0},
		{"another GPU driver branch warns", Version, map[string]*daemon.Fact{FactGPUDriver: fact("580.10")}, 0, 1},
		{"a CUDA version the machine lacks warns", Version, map[string]*daemon.Fact{FactCUDA: fact("12.8", "11.8")}, 0, 1},
		{"one of the machine's CUDA versions is fine", Version, map[string]*daemon.Fact{FactCUDA: fact("13.2")}, 0, 0},
		{"a fact the machine does not report is not compared", Version, map[string]*daemon.Fact{"gpu.model": fact("H100"), FactPlugin("gpu"): fact("v9")}, 0, 0},
	}
	for _, c := range cases {
		blocks, warnings := Check(&daemon.Manifest{Version: c.version, Facts: c.dump}, machine)
		if len(blocks) != c.blocks || len(warnings) != c.warnings {
			t.Errorf("%s: blocks %v, warnings %v, want %d and %d", c.name, blocks, warnings, c.blocks, c.warnings)
		}
	}
}

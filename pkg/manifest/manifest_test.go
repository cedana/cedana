package manifest

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/internal/cedana/filesystem"
	"github.com/cedana/cedana/pkg/plugins"
)

func TestWriteThenRead(t *testing.T) {
	ctx := context.Background()
	storage := &filesystem.Storage{}
	dump := t.TempDir() + "/job.tar.lz4"

	if _, err := Read(ctx, storage, dump); err == nil {
		t.Fatal("read a manifest that was never written")
	}

	req := &daemon.DumpReq{Name: "job", Type: "runc", Labels: map[string]string{"cedana.ai/checkpoint": "c1", LabelStreams: "img-0,img-1"}}
	wrote := map[string]*daemon.Part{"streamer": nil, "gpu": NewPart("", 0, map[string]string{FactChecksum: "sha256:ab", FactParent: ""})}
	installed := []plugins.Plugin{
		{Name: "runc", Type: plugins.SUPPORTED, Version: "v1.2.3", Status: plugins.INSTALLED},
		{Name: "criu", Type: plugins.EXTERNAL, Version: "v4.1", Status: plugins.INSTALLED},
		{Name: "streamer", Type: plugins.EXTERNAL, Version: "v0.1", Status: plugins.INSTALLED},
		{Name: "oci-runtime", Type: plugins.EXTERNAL, Version: "v0.2", Status: plugins.INSTALLED}, // writes no part of a dump
		{Name: "gpu", Type: plugins.EXTERNAL, Version: "v9", Format: 1, Facts: map[string]string{"cuda.version": "13.0"}, Status: plugins.INSTALLED},
		{Name: "storage/s3", Type: plugins.SUPPORTED, Version: "v1", Status: plugins.INSTALLED}, // on the machine, not needed by this dump
		{Name: "crun", Type: plugins.SUPPORTED, Version: "v1", Status: plugins.AVAILABLE},
	}
	if err := Write(ctx, storage, New(req, &daemon.DumpResp{}, dump, 42, wrote, installed)); err != nil {
		t.Fatal(err)
	}

	m, err := Read(ctx, storage, dump+"/")
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "job" || m.Path != dump || m.Size != 42 || Checksum(m) != "sha256:ab" {
		t.Errorf("manifest = %v", m)
	}
	if m.Labels["cedana.ai/checkpoint"] != "c1" {
		t.Errorf("labels = %v", m.Labels)
	}
	if len(m.Parts) != 4 || m.Parts["streamer"].GetVersion() != "v0.1" || m.Parts[PartCRIU] == nil || m.Parts[PartCedana].GetFacts()[FactArch] == nil ||
		m.Parts[PartCedana].GetFormat() != Format || !slices.Equal(m.Parts[PartCedana].GetFacts()[FactPlugins].GetValues(), []string{"runc"}) ||
		m.Parts["gpu"].GetFacts()["cuda.version"].GetValues()[0] != "13.0" || m.Parts["gpu"].GetFacts()[FactParent] != nil {
		t.Errorf("parts = %v, want cedana with the plugin of the dump's type, criu, gpu and streamer", m.Parts)
	}
	if m.Parts["gpu"].GetVersion() != "v9" || m.Parts["gpu"].GetFormat() != 1 {
		t.Errorf("gpu = %v, want the installed plugin", m.Parts["gpu"])
	}
	// By a workload that has run since before that one was installed
	wrote["gpu"] = NewPart("v8", 2, nil)
	if gpu := New(req, &daemon.DumpResp{}, dump, 42, wrote, installed).Parts["gpu"]; gpu.GetVersion() != "v8" || gpu.GetFormat() != 2 {
		t.Errorf("gpu = %v, want what wrote it", gpu)
	}
	machine := Machine(installed)
	if got := machine[PartCedana].GetFacts()[FactPlugins].GetValues(); !slices.Equal(got, []string{"runc", "storage/s3"}) || machine["runc"] != nil || machine["oci-runtime"].GetVersion() != "v0.2" {
		t.Errorf("machine = %v, want cedana with its installed plugins, and each component released on its own", machine)
	}
	if blocks, warnings := Check(m, Machine(installed), nil); len(blocks)+len(warnings) != 0 {
		t.Errorf("a dump just written cannot be restored here: %v %v", blocks, warnings)
	}
}

func TestCheck(t *testing.T) {
	fact := func(v ...string) *daemon.Fact { return &daemon.Fact{Values: v} }
	part := func(format uint32, release string, facts map[string]*daemon.Fact) *daemon.Part {
		return &daemon.Part{Format: format, Version: release, Facts: facts}
	}
	machine := map[string]*daemon.Part{
		PartCedana: part(6, "v1.0.0", map[string]*daemon.Fact{FactArch: fact("amd64"), FactKernel: fact("6.8.0-1018-aws"), FactPlugins: fact("containerd", "runc")}),
		PartCRIU:   part(6, "v4.1.2", nil),
		"gpu":      part(6, "v0.6.1", map[string]*daemon.Fact{"driver": fact("570.86.15"), "runtime": fact("13.0")}),
		"streamer": part(0, "v0.1.0", nil), // does not say its format
	}
	plugin := []Rule{
		{Part: "gpu", Fact: "driver", Holds: SameMajor},
		{Part: "gpu", Fact: "runtime", Holds: NotNewer},
	}
	dump := func(name string, format uint32, release string, facts map[string]*daemon.Fact) map[string]*daemon.Part {
		return map[string]*daemon.Part{name: {Format: format, Version: release, Facts: facts}}
	}
	cases := []struct {
		name             string
		parts            map[string]*daemon.Part
		blocks, warnings int
	}{
		{"same machine", machine, 0, 0},
		{"a manifest without parts", nil, 0, 0},
		// Only formats decide, each component's against its own: releases are never compared.
		{"same format, any release", dump(PartCRIU, 6, "v3.0.0", nil), 0, 0},
		{"4 formats behind is read", dump(PartCRIU, 2, "v4.1.2", nil), 0, 0},
		{"5 formats behind is not", dump(PartCRIU, 1, "v4.1.2", nil), 1, 0},
		{"a newer format than this machine's", dump("gpu", 7, "v0.7.0", nil), 1, 1},
		{"a newer release in this machine's format only warns", dump("gpu", 6, "v0.7.0", nil), 0, 1},
		{"a dump's part without a format is not compared", dump("gpu", 0, "v0.6.1", nil), 0, 0},
		{"a machine's component without a format is not compared", dump("streamer", 9, "v0.1.0", nil), 0, 0},
		{"a part whose component is not installed", dump("elsewhere", 1, "v1.0.0", nil), 1, 0},
		{"plugins the machine has", dump(PartCedana, 6, "v1.0.0", map[string]*daemon.Fact{FactPlugins: fact("runc")}), 0, 0},
		{"plugins the machine lacks, each named", dump(PartCedana, 6, "v1.0.0", map[string]*daemon.Fact{FactPlugins: fact("podman", "storage/s3")}), 2, 0},
		{"a plugin as a part of its own, as dumps had them before", dump("runc", 9, "v2.0.0", nil), 0, 0},
		{"one the machine lacks", dump("storage/s3", 1, "v1.0.0", nil), 1, 0},
		{"other arch", dump(PartCedana, 6, "v1.0.0", map[string]*daemon.Fact{FactArch: fact("arm64")}), 1, 0},
		{"newer kernel warns", dump(PartCedana, 6, "v1.0.0", map[string]*daemon.Fact{FactKernel: fact("6.11.0")}), 0, 1},
		{"older kernel is fine", dump(PartCedana, 6, "v1.0.0", map[string]*daemon.Fact{FactKernel: fact("5.15.0")}), 0, 0},
		{"another major version warns", dump("gpu", 6, "v0.6.1", map[string]*daemon.Fact{"driver": fact("580.10")}), 0, 1},
		{"the same major version is fine", dump("gpu", 6, "v0.6.1", map[string]*daemon.Fact{"driver": fact("570.211.01")}), 0, 0},
		{"a newer version than the machine's warns", dump("gpu", 6, "v0.6.1", map[string]*daemon.Fact{"runtime": fact("13.2")}), 0, 1},
		{"an older version is fine", dump("gpu", 6, "v0.6.1", map[string]*daemon.Fact{"runtime": fact("12.8")}), 0, 0},
		{"a fact the machine does not report is not compared", dump("gpu", 6, "v0.6.1", map[string]*daemon.Fact{"model": fact("H100"), FactChecksum: fact("sha256:abc")}), 0, 0},
	}
	for _, c := range cases {
		blocks, warnings := Check(&daemon.Manifest{Parts: c.parts}, machine, plugin)
		if len(blocks) != c.blocks || len(warnings) != c.warnings {
			t.Errorf("%s: blocks %v, warnings %v, want %d and %d", c.name, blocks, warnings, c.blocks, c.warnings)
		}
	}
}

// named is storage that names its own files: not the local filesystem, though not
// remote either.
type named struct {
	filesystem.Storage
	dir     string
	created []string
}

func (n *named) Create(ctx context.Context, path string) (io.WriteCloser, error) {
	n.created = append(n.created, path)
	return n.Storage.Create(ctx, n.dir+strings.TrimPrefix(path, "csx:/"))
}

func (n *named) IsRemote() bool { return false }

// Only the local filesystem gets the manifest beside it first and renamed; other storage is
// written in place.
func TestWriteInPlaceOffTheFilesystem(t *testing.T) {
	ctx := context.Background()
	storage := &named{dir: t.TempDir()}
	dump := "csx://job.tar"
	if err := Write(ctx, storage, New(&daemon.DumpReq{Name: "job"}, &daemon.DumpResp{}, dump, 1, nil, nil)); err != nil {
		t.Fatal(err)
	}
	if len(storage.created) != 1 || storage.created[0] != Path(dump) {
		t.Errorf("created %v, want only %s", storage.created, Path(dump))
	}
}

package manifest

import (
	"context"
	"io"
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
		{Name: "criu", Version: "v4.1", Status: plugins.INSTALLED},
		{Name: "gpu", Version: "v9", Status: plugins.INSTALLED},
		{Name: "storage/s3", Version: "v1", Status: plugins.INSTALLED}, // on the machine, no part of this dump
		{Name: "crun", Version: "v1", Status: plugins.AVAILABLE},
	}
	if err := Write(ctx, storage, New(req, resp, dump, 42, installed)); err != nil {
		t.Fatal(err)
	}

	m, err := Read(ctx, storage, dump+"/")
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != Version || m.Name != "job" || m.Path != dump || m.Size != 42 || GPUChecksum(m) != "sha256:ab" {
		t.Errorf("manifest = %v", m)
	}
	if m.Labels["cedana.ai/checkpoint"] != "c1" {
		t.Errorf("labels = %v", m.Labels)
	}
	if len(m.Parts) != 4 || m.Parts["runc"].GetVersion() != "v1.2.3" || m.Parts[PartCedana].GetFacts()[FactArch] == nil || m.Parts[PartCedana].GetOldestFormat() != 0 {
		t.Errorf("parts = %v, want cedana, criu, gpu and the plugin of the dump's type", m.Parts)
	}
	if blocks, warnings := Check(m, Machine(installed)); len(blocks)+len(warnings) != 0 {
		t.Errorf("a dump just written cannot be restored here: %v %v", blocks, warnings)
	}
}

func TestCheck(t *testing.T) {
	defer func(v, o string) { version.Version, version.OldestRestorable = v, o }(version.Version, version.OldestRestorable)
	version.Version, version.OldestRestorable = "v0.9.260", "v0.9.255"

	fact := func(v ...string) *daemon.Fact { return &daemon.Fact{Values: v} }
	part := func(format uint32, release string, facts map[string]*daemon.Fact) *daemon.Part {
		return &daemon.Part{Format: format, OldestFormat: 2, Version: release, Facts: facts}
	}
	machine := map[string]*daemon.Part{
		PartCedana: part(3, "v0.9.260", map[string]*daemon.Fact{FactArch: fact("amd64"), FactKernel: fact("6.8.0-1018-aws")}),
		PartCRIU:   part(3, "v4.1.2", nil),
		PartGPU:    part(3, "v0.6.1", map[string]*daemon.Fact{FactGPUDriver: fact("570.86.15"), FactCUDA: fact("12.8", "13.2")}),
	}
	dump := func(name string, format uint32, release string, facts map[string]*daemon.Fact) map[string]*daemon.Part {
		return map[string]*daemon.Part{name: {Format: format, Version: release, Facts: facts}}
	}
	cases := []struct {
		name             string
		version          uint32
		parts            map[string]*daemon.Part
		blocks, warnings int
	}{
		{"same machine", Version, machine, 0, 0},
		{"a manifest without parts", Version, nil, 0, 0},
		{"newer manifest", Version + 1, nil, 1, 0},
		{"no manifest version", 0, nil, 1, 0},
		// The format decides, not the release: an old release's part in a format still read restores.
		{"older release, format still read", Version, dump(PartCRIU, 2, "v3.0.0", nil), 0, 0},
		{"format no longer read", Version, dump(PartCRIU, 1, "v4.1.2", nil), 1, 0},
		{"format newer than this machine reads", Version, dump(PartGPU, 4, "v0.7.0", nil), 1, 1},
		{"newer release in a format this machine reads only warns", Version, dump(PartGPU, 3, "v0.7.0", nil), 0, 1},
		{"a part whose component is not installed", Version, dump("storage/s3", 1, "v0.9.260", nil), 1, 0},
		{"oldest cedana release kept", Version, dump(PartCedana, 3, "v0.9.255", nil), 0, 0},
		{"build after the oldest release", Version, dump(PartCedana, 3, "v0.9.255-3-gabc", nil), 0, 0},
		{"not a release", Version, dump(PartCedana, 3, "dev", nil), 0, 0},
		{"cedana release too old", Version, dump(PartCedana, 3, "v0.9.254", nil), 1, 0},
		{"other arch", Version, dump(PartCedana, 3, "v0.9.260", map[string]*daemon.Fact{FactArch: fact("arm64")}), 1, 0},
		{"newer kernel warns", Version, dump(PartCedana, 3, "v0.9.260", map[string]*daemon.Fact{FactKernel: fact("6.11.0")}), 0, 1},
		{"older kernel is fine", Version, dump(PartCedana, 3, "v0.9.260", map[string]*daemon.Fact{FactKernel: fact("5.15.0")}), 0, 0},
		{"another GPU driver branch warns", Version, dump(PartGPU, 3, "v0.6.1", map[string]*daemon.Fact{FactGPUDriver: fact("580.10")}), 0, 1},
		{"a CUDA version the machine lacks warns", Version, dump(PartGPU, 3, "v0.6.1", map[string]*daemon.Fact{FactCUDA: fact("12.8", "11.8")}), 0, 1},
		{"one of the machine's CUDA versions is fine", Version, dump(PartGPU, 3, "v0.6.1", map[string]*daemon.Fact{FactCUDA: fact("13.2")}), 0, 0},
		{"a fact the machine does not report is not compared", Version, dump(PartGPU, 3, "v0.6.1", map[string]*daemon.Fact{"model": fact("H100"), FactGPUChecksum: fact("sha256:abc")}), 0, 0},
	}
	for _, c := range cases {
		blocks, warnings := Check(&daemon.Manifest{Version: c.version, Parts: c.parts}, machine)
		if len(blocks) != c.blocks || len(warnings) != c.warnings {
			t.Errorf("%s: blocks %v, warnings %v, want %d and %d", c.name, blocks, warnings, c.blocks, c.warnings)
		}
	}
}

// named is storage that names its own files, as CSX does: not the local filesystem, though not
// remote either.
type named struct {
	filesystem.Storage
	created []string
}

func (n *named) Create(ctx context.Context, path string) (io.WriteCloser, error) {
	n.created = append(n.created, path)
	return n.Storage.Create(ctx, path)
}

func (n *named) IsRemote() bool { return false }

// Only the local filesystem gets the manifest beside it first and renamed; other storage is
// written in place.
func TestWriteInPlaceOffTheFilesystem(t *testing.T) {
	ctx := context.Background()
	storage := &named{}
	dump := t.TempDir() + "/job.tar"
	if err := Write(ctx, storage, New(&daemon.DumpReq{Name: "job"}, &daemon.DumpResp{}, dump, 1, nil)); err != nil {
		t.Fatal(err)
	}
	if len(storage.created) != 1 || storage.created[0] != Path(dump) {
		t.Errorf("created %v, want only %s", storage.created, Path(dump))
	}
}

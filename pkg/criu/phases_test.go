package criu

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"github.com/cedana/cedana/pkg/keys"
	"github.com/cedana/cedana/pkg/profiling"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// CRIU's notifications, in the order it sends them, are its phases.
func TestPhases(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pages-1.img"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	dump := []string{"pre-dump", "network-lock", "query-ext-files", "post-dump", "network-unlock"}
	restore := []string{"pre-restore", "setup-namespaces", "post-setup-namespaces", "post-restore", "pre-resume", "network-unlock", "post-resume"}
	for _, c := range []struct {
		name    string
		scripts []string
		running bool
		err     error
		want    string
	}{
		{"dump", dump, true, nil, "prepare,freeze,network lock,process scan,process dump,resume"},
		{"dump that ends the processes", dump, false, nil, "prepare,freeze,network lock,process scan,process dump,stop"},
		{"dump that fails", dump[:3], true, errors.New("no"), "prepare,freeze,network lock,process scan,process dump"},
		{"dump on the host's network", []string{"pre-dump", "query-ext-files", "post-dump"}, true, nil, "prepare,freeze,process scan,process dump,resume"},
		{"restore", restore, false, nil, "prepare,namespace restore,process restore,post-restore,resume"},
		{"restore on the host's namespaces", []string{"pre-restore", "skip-namespaces", "post-restore", "pre-resume"}, false, nil, "prepare,namespace restore,process restore,post-restore,resume"},
	} {
		ctx, end := profiling.StartTiming(context.Background(), "operation")
		p := phases{ctx: ctx, opts: &criu.CriuOpts{LeaveRunning: proto.Bool(c.running), ImagesDir: proto.String(dir)}}
		for _, script := range c.scripts {
			p.notified(script)
			p.handled(script)
		}
		p.end(c.err)
		end()

		var names []string
		data := ctx.Value(keys.PROFILING_CONTEXT_KEY).(*profiling.Data)
		for _, s := range data.Steps {
			names = append(names, s.Name)
			if (s.Name == PHASE_DUMP || s.Name == PHASE_RESTORE) && s.IO != 4096 {
				t.Errorf("%s: %s of %d bytes, not the memory's 4096", c.name, s.Name, s.IO)
			}
		}
		if got := strings.Join(names, ","); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
		if last := data.Steps[len(data.Steps)-1]; (last.Error != "") != (c.err != nil) {
			t.Errorf("%s: the phase it failed in says %q", c.name, last.Error)
		}
	}
}

// How long the processes were frozen is CRIU's own figure.
func TestFrozen(t *testing.T) {
	dir := t.TempDir()
	p := phases{opts: &criu.CriuOpts{ImagesDir: proto.String(dir)}}
	if _, ok := p.frozen(); ok {
		t.Error("frozen for some time without statistics")
	}
	var dump []byte
	for field, us := range []uint64{1500, 250000, 99, 98} { // freezing, frozen, memdump, memwrite
		dump = protowire.AppendTag(dump, protowire.Number(field+1), protowire.VarintType)
		dump = protowire.AppendVarint(dump, us)
	}
	stats := protowire.AppendBytes(protowire.AppendTag(make([]byte, 12), 1, protowire.BytesType), dump)
	if err := os.WriteFile(filepath.Join(dir, STATS_FILE), stats, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, ok := p.frozen(); !ok || got != 251500*time.Microsecond {
		t.Errorf("frozen for %s, %v", got, ok)
	}
}

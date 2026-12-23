package gpu

import (
	"context"
	"testing"

	"buf.build/gen/go/cedana/cedana-gpu/protocolbuffers/go/gpu"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/keys"
)

// A restore from a signed checkpoint stands only if the plugin reports having checked the
// files the daemon left to it.
func TestCheckFiles(t *testing.T) {
	before := config.Global.Checkpoint.Signing
	defer func() { config.Global.Checkpoint.Signing = before }()

	signed := context.WithValue(context.Background(), keys.GPU_EXPECTED_FILES_CONTEXT_KEY, "sha256:aa")
	cases := []struct {
		name     string
		ctx      context.Context
		mode     string
		checksum string
		fails    bool
	}{
		{"checked", signed, "require", "sha256:00;files=sha256:aa", false},
		{"checked, GPU verify off", signed, "require", "files=sha256:aa", false},
		{"plugin that does not check", signed, "require", "sha256:00", true},
		{"plugin checked other files", signed, "require", "files=sha256:bb", true},
		{"not checked, warn", signed, "warn", "", false},
		{"nothing left to the plugin", context.Background(), "require", "", false},
	}
	for _, c := range cases {
		config.Global.Checkpoint.Signing = c.mode
		err := checkFiles(c.ctx, &gpu.VerifySummary{Checksum: c.checksum})
		if (err != nil) != c.fails {
			t.Errorf("%s: got %v", c.name, err)
		}
	}
}

package cmd

import (
	"context"
	"slices"
	"testing"

	"github.com/cedana/cedana/pkg/flags"
	"github.com/cedana/cedana/plugins/slurm/internal/scratch"
	slurm_flags "github.com/cedana/cedana/plugins/slurm/pkg/flags"
	slurm_keys "github.com/cedana/cedana/plugins/slurm/pkg/keys"
	"github.com/spf13/cobra"
)

// A command with the flags withScratch reads, parsed from args
func scratchCmd(t *testing.T, args ...string) *cobra.Command {
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.Flags().Bool(flags.NoServerFlag.Full, false, "")
	cmd.Flags().StringArray(slurm_flags.ScratchDirFlag.Full, nil, "")
	cmd.Flags().Uint64(slurm_flags.ScratchMaxSizeFlag.Full, 0, "")
	if err := cmd.Flags().Parse(args); err != nil {
		t.Fatal(err)
	}
	return cmd
}

func TestWithScratch(t *testing.T) {
	cmd := scratchCmd(t, "--no-server", "--scratch-dir=/scratch/slurm-%j", "--scratch-dir=/scratch/%j.d", "--scratch-max-size=16")
	if err := withScratch(cmd); err != nil {
		t.Fatal(err)
	}
	got, _ := cmd.Context().Value(slurm_keys.SCRATCH_CONTEXT_KEY).(scratch.Settings)
	if !slices.Equal(got.Patterns, []string{"/scratch/slurm-%j", "/scratch/%j.d"}) || got.MaxSize != 16 {
		t.Errorf("settings = %+v", got)
	}

	cmd = scratchCmd(t, "--no-server")
	if err := withScratch(cmd); err != nil || cmd.Context().Value(slurm_keys.SCRATCH_CONTEXT_KEY) != nil {
		t.Errorf("without --scratch-dir: %v, %v", err, cmd.Context().Value(slurm_keys.SCRATCH_CONTEXT_KEY))
	}
	// A daemon would get the request without them
	if err := withScratch(scratchCmd(t, "--scratch-dir=/scratch/slurm-%j")); err == nil {
		t.Error("without --no-server: accepted, want an error")
	}
	if err := withScratch(scratchCmd(t, "--no-server", "--scratch-dir=scratch/slurm-%j")); err == nil {
		t.Error("a relative pattern: accepted, want an error")
	}
}

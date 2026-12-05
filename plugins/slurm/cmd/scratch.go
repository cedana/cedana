package cmd

import (
	"context"
	"fmt"

	"github.com/cedana/cedana/pkg/flags"
	"github.com/cedana/cedana/plugins/slurm/internal/scratch"
	slurm_flags "github.com/cedana/cedana/plugins/slurm/pkg/flags"
	slurm_keys "github.com/cedana/cedana/plugins/slurm/pkg/keys"
	"github.com/spf13/cobra"
)

// withScratch puts the job's scratch directories, from --scratch-dir and --scratch-max-size
// (cedana-slurm's SPANK plugin passes them), in the command's context, which the plugin's dump and
// restore read. Only a dump or restore in this process (--no-server) has that context: a daemon
// would get the request without them.
func withScratch(cmd *cobra.Command) error {
	patterns, _ := cmd.Flags().GetStringArray(slurm_flags.ScratchDirFlag.Full)
	if len(patterns) == 0 {
		return nil
	}
	if noServer, _ := cmd.Flags().GetBool(flags.NoServerFlag.Full); !noServer {
		return fmt.Errorf("--%s needs --%s", slurm_flags.ScratchDirFlag.Full, flags.NoServerFlag.Full)
	}
	for _, pattern := range patterns {
		if err := scratch.Validate(pattern); err != nil {
			return fmt.Errorf("--%s: %w", slurm_flags.ScratchDirFlag.Full, err)
		}
	}
	maxSize, _ := cmd.Flags().GetUint64(slurm_flags.ScratchMaxSizeFlag.Full) // a dump's only
	cmd.SetContext(context.WithValue(cmd.Context(), slurm_keys.SCRATCH_CONTEXT_KEY,
		scratch.Settings{Patterns: patterns, MaxSize: maxSize}))
	return nil
}

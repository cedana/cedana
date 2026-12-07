package cmd

import (
	"context"
	"fmt"
	"strconv"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	slurmpb "buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/slurm"
	"github.com/cedana/cedana/pkg/flags"
	"github.com/cedana/cedana/pkg/keys"
	"github.com/cedana/cedana/plugins/slurm/internal/filesystem"
	slurm_flags "github.com/cedana/cedana/plugins/slurm/pkg/flags"
	slurm_keys "github.com/cedana/cedana/plugins/slurm/pkg/keys"
	slurm_utils "github.com/cedana/cedana/plugins/slurm/pkg/utils"
	"github.com/spf13/cobra"
)

func init() {
	DumpCmd.PersistentFlags().String(slurm_flags.JidFlag.Full, "", "Slurm job id")
	DumpCmd.PersistentFlags().String(slurm_flags.PidFlag.Full, "", "PID of the job process to dump")
	DumpCmd.PersistentFlags().StringArray(slurm_flags.ScratchDirFlag.Full, nil, "a scratch directory pattern of the job, e.g. /scratch/slurm-%j (repeatable)")
	DumpCmd.PersistentFlags().Uint64(slurm_flags.ScratchMaxSizeFlag.Full, 0, "the most bytes of scratch directory contents to carry (default 10 GiB)")
}

var DumpCmd = &cobra.Command{
	Use:    "slurm [args...]",
	Short:  "Dump a Slurm job",
	Args:   cobra.NoArgs,
	Hidden: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		req, ok := cmd.Context().Value(keys.DUMP_REQ_CONTEXT_KEY).(*daemon.DumpReq)
		if !ok {
			return fmt.Errorf("invalid dump request in context")
		}

		// The JID can arrive via --jid (direct `dump slurm --jid`) or as the
		// positional argument (`dump job <JID>` invokes this command with the JID
		// as a positional arg, not the flag).
		jidStr, _ := cmd.Flags().GetString(slurm_flags.JidFlag.Full)
		if jidStr == "" {
			if pos := cmd.Flags().Args(); len(pos) > 0 {
				jidStr = pos[0]
			}
		}
		jid, err := strconv.ParseUint(jidStr, 10, 32)
		if err != nil {
			return fmt.Errorf("invalid job id %q: %v", jidStr, err)
		}

		// PID is optional: the direct dump path passes --pid, but a daemon-managed
		// `dump job <JID>` resolves the PID server-side from the job record, so an
		// empty --pid must not be a parse error.
		var pid uint64
		if pidStr, _ := cmd.Flags().GetString(slurm_flags.PidFlag.Full); pidStr != "" {
			pid, err = strconv.ParseUint(pidStr, 10, 32)
			if err != nil {
				return fmt.Errorf("invalid pid %q: %v", pidStr, err)
			}
		}

		req.Type = "slurm"
		req.Details = &daemon.Details{Slurm: &slurmpb.Slurm{
			JobID: uint32(jid),
			PID:   uint32(pid),
		}}

		if err := withScratch(cmd); err != nil {
			return err
		}

		// A dump in this process: its working files go in a directory of their own, so they can be
		// told apart from the job's (see the private mounts, in filesystem). Mode 0711: the staging
		// directory made inside is handed to the job's user, whose GPU controller writes there, so
		// that user must be able to reach it. Removed when the command is done, as the dump itself
		// runs after this, in the dump command's PersistentPostRunE.
		if noServer, _ := cmd.Flags().GetBool(flags.NoServerFlag.Full); noServer {
			removeTempDir, err := slurm_utils.UseOwnTempDir(0o711)
			if err != nil {
				return fmt.Errorf("Error creating working directory: %v", err)
			}
			cobra.OnFinalize(removeTempDir)
		}

		return nil
	},
}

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
		if err := filesystem.ValidateScratchDir(pattern); err != nil {
			return fmt.Errorf("--%s: %w", slurm_flags.ScratchDirFlag.Full, err)
		}
	}
	maxSize, _ := cmd.Flags().GetUint64(slurm_flags.ScratchMaxSizeFlag.Full) // a dump's only
	cmd.SetContext(context.WithValue(cmd.Context(), slurm_keys.SCRATCH_CONTEXT_KEY,
		filesystem.ScratchSettings{Patterns: patterns, MaxSize: maxSize}))
	return nil
}

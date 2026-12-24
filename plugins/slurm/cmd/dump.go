package cmd

import (
	"fmt"
	"strconv"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	slurmpb "buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/slurm"
	"github.com/cedana/cedana/pkg/flags"
	"github.com/cedana/cedana/pkg/keys"
	slurm_flags "github.com/cedana/cedana/plugins/slurm/pkg/flags"
	slurm_utils "github.com/cedana/cedana/plugins/slurm/pkg/utils"
	"github.com/spf13/cobra"
)

func init() {
	DumpCmd.PersistentFlags().String(slurm_flags.JidFlag.Full, "", "Slurm job id")
	DumpCmd.PersistentFlags().String(slurm_flags.PidFlag.Full, "", "PID of the job process to dump")
	DumpCmd.PersistentFlags().String(slurm_flags.ScratchDirFlag.Full, "", "the job's scratch directory pattern, e.g. /scratch/slurm-%j")
	DumpCmd.PersistentFlags().Uint64(slurm_flags.ScratchDirMaxSizeFlag.Full, 0, "the most bytes of scratch directory contents to carry (default 10 GiB)")
	DumpCmd.PersistentFlags().Bool(slurm_flags.RequirePostSeizeCredCheckFlag.Full, false, "require post-seize credential verification (requires --no-server; always enforced by this engine and rejected by older engines)")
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

		scratchDir, _ := cmd.Flags().GetString(slurm_flags.ScratchDirFlag.Full)
		scratchDirMaxSize, _ := cmd.Flags().GetUint64(slurm_flags.ScratchDirMaxSizeFlag.Full)

		req.Type = "slurm"
		req.Details = &daemon.Details{Slurm: &slurmpb.Slurm{
			JobID:             uint32(jid),
			PID:               uint32(pid),
			ScratchDir:        scratchDir,
			ScratchDirMaxSize: scratchDirMaxSize,
		}}

		noServer, _ := cmd.Flags().GetBool(flags.NoServerFlag.Full)
		requireCredCheck, _ := cmd.Flags().GetBool(slurm_flags.RequirePostSeizeCredCheckFlag.Full)
		if requireCredCheck && !noServer {
			return fmt.Errorf("--%s requires --%s", slurm_flags.RequirePostSeizeCredCheckFlag.Full, flags.NoServerFlag.Full)
		}

		// A dump in this process: its working files go in a directory of their own, so they can be
		// told apart from the job's (see the private mounts, in filesystem). Mode 0711: the staging
		// directory made inside is handed to the job's user, whose GPU controller writes there, so
		// that user must be able to reach it. Removed when the command is done, as the dump itself
		// runs after this, in the dump command's PersistentPostRunE.
		if noServer {
			removeTempDir, err := slurm_utils.UseOwnTempDir(0o711)
			if err != nil {
				return fmt.Errorf("Error creating working directory: %v", err)
			}
			cobra.OnFinalize(removeTempDir)
		}

		return nil
	},
}

package cmd

import (
	"context"
	"strings"
	"testing"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/flags"
	"github.com/cedana/cedana/pkg/keys"
	slurm_flags "github.com/cedana/cedana/plugins/slurm/pkg/flags"
	"github.com/spf13/cobra"
)

func TestDumpCmdRequirePostSeizeCredCheckRequiresNoServer(t *testing.T) {
	run := func(extraArgs ...string) error {
		root := &cobra.Command{Use: "dump"}
		root.PersistentFlags().Bool(flags.NoServerFlag.Full, false, "")

		cmdCopy := *DumpCmd
		cmdCopy.ResetFlags()
		cmdCopy.PersistentFlags().String(slurm_flags.JidFlag.Full, "", "")
		cmdCopy.PersistentFlags().String(slurm_flags.PidFlag.Full, "", "")
		cmdCopy.PersistentFlags().String(slurm_flags.ScratchDirFlag.Full, "", "")
		cmdCopy.PersistentFlags().Uint64(slurm_flags.ScratchDirMaxSizeFlag.Full, 0, "")
		cmdCopy.PersistentFlags().Bool(slurm_flags.RequirePostSeizeCredCheckFlag.Full, false, "")
		root.AddCommand(&cmdCopy)

		req := &daemon.DumpReq{}
		ctx := context.WithValue(context.Background(), keys.DUMP_REQ_CONTEXT_KEY, req)
		root.SetArgs(append([]string{"slurm", "--jid", "123", "--pid", "456"}, extraArgs...))
		return root.ExecuteContext(ctx)
	}

	err := run("--" + slurm_flags.RequirePostSeizeCredCheckFlag.Full)
	if err == nil || !strings.Contains(err.Error(), "--"+flags.NoServerFlag.Full) {
		t.Fatalf("daemon mode with --require-post-seize-cred-check: got err=%v, want error requiring --no-server", err)
	}

	if err := run("--"+slurm_flags.RequirePostSeizeCredCheckFlag.Full, "--"+flags.NoServerFlag.Full); err != nil {
		t.Fatalf("serverless mode with --require-post-seize-cred-check: unexpected err=%v", err)
	}
}

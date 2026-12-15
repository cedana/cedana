package cmd

import (
	"fmt"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/manifest"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(checkpointCmd)
	checkpointCmd.AddCommand(checkpointKeygenCmd)
	checkpointCmd.AddCommand(checkpointVerifyCmd)
}

var checkpointCmd = &cobra.Command{
	Use:   "checkpoint",
	Short: "Checkpoint signing and verification",
}

var checkpointKeygenCmd = &cobra.Command{
	Use:   "keygen <path>",
	Short: "Generate a checkpoint signing key at <path>, and its public key at <path>.pub",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := manifest.GenerateKey(args[0])
		if err != nil {
			return err
		}
		fmt.Printf("Generated %s key %s\n", manifest.ALGORITHM, id)
		fmt.Printf("  checkpoint.signing_key: %s (keep private, on nodes that checkpoint)\n", args[0])
		fmt.Printf("  checkpoint.trusted_keys: %s.pub (on nodes that restore)\n", args[0])
		return nil
	},
}

// shortcut: verifies a checkpoint directory only, add tarballs and remote storage when
// someone needs to check those without restoring them.
var checkpointVerifyCmd = &cobra.Command{
	Use:   "verify <dir>",
	Short: "Verify a checkpoint directory against the trusted keys (checkpoint.trusted_keys)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		signed, err := manifest.VerifyChain(args[0], config.Global.Checkpoint.TrustedKeys, false, nil)
		if err != nil {
			return err
		}
		fmt.Printf("OK: %s, signed on %s at %s (cedana %s), %d files\n",
			signed.Name, signed.Host, signed.Created.Format("2006-01-02 15:04:05 MST"), signed.Cedana, len(signed.Files))
		return nil
	},
}

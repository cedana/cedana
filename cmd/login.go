package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/login"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(loginCmd)
}

var loginCmd = &cobra.Command{
	Use:   "login [token]",
	Short: "Log this machine in to Cedana, to install plugins (reads the token from stdin if not given)",
	Long: "Log this machine in to Cedana with a token from the Cedana UI (\"Add a cluster or machine\"). It may then " +
		"install the plugins your organization's agreement includes. Once is enough: the login is kept in " +
		"the config. The nodes of a cluster need none.",
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if !utils.IsRootUser() {
			return errors.New("run with sudo: the login is kept in a config only root can read")
		}
		if _, err := os.Stat(config.Global.Door); err == nil {
			return errors.New("this machine is a node of a Cedana cluster, which installs its plugins: it needs no login")
		}
		var token string
		if len(args) > 0 {
			token = args[0]
		} else {
			if isatty.IsTerminal(os.Stdin.Fd()) {
				fmt.Fprint(os.Stderr, "Token: ")
			}
			token, _ = bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
		}
		if token = strings.TrimSpace(token); token == "" {
			return errors.New("a token is needed: create one in the Cedana UI (\"Add a cluster or machine\")")
		}
		credential, err := login.Login(cmd.Context(), token)
		if err != nil {
			return err
		}
		includes := "no restricted plugins"
		if len(credential.Capabilities) > 0 {
			includes = strings.Join(credential.Capabilities, ", ")
		}
		fmt.Printf("Logged in. Your organization's agreement includes: %s\n", includes)
		fmt.Println("Install plugins with: sudo cedana plugin install criu")
		return nil
	},
}

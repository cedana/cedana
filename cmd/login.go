package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/login"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
)

func init() {
	loginCmd.Flags().Bool("with-key", false, "read an access key from standard input, instead of asking someone to approve the login")
	rootCmd.AddCommand(loginCmd)
	rootCmd.AddCommand(logoutCmd)
}

var loginCmd = &cobra.Command{
	Use:   "login [address of the Cedana UI]",
	Short: "Log this machine in to Cedana, to install plugins and use Cedana Storage",
	Long: "Log this machine in to Cedana, to install the plugins that your organization's agreement includes and to use " +
		"Cedana Storage (cedana://). It shows a page of your organization's Cedana UI, where someone approves the login. The machine " +
		"then has an access key of its own, kept as access_key in the config, until it is logged out or the key is removed in the UI.\n\n" +
		"Where nobody can approve it, create an access key for a machine in the UI and pass it with --with-key, or set " +
		"CEDANA_ACCESS_KEY, which needs no login. The nodes of a cluster need neither.",
	Example: "  sudo cedana login acme.cedana.ai\n  sudo cedana login --with-key < key.txt",
	Args:    cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if !utils.IsRootUser() {
			return errors.New("run with sudo: the login is kept in a config only root can read")
		}
		if _, err := os.Stat(config.Global.Door); err == nil {
			return errors.New("this machine is a node of a Cedana cluster, which installs its plugins: it needs no login")
		}
		withKey, _ := cmd.Flags().GetBool("with-key")
		set := os.Getenv(config.EnvVar("access_key"))
		if set != "" && !withKey {
			return errors.New("the access key is set by CEDANA_ACCESS_KEY, which is used in place of a login: unset it first")
		}
		input := bufio.NewReader(cmd.InOrStdin())
		ctx := cmd.Context()

		var key *login.Key
		if withKey {
			secret, _ := input.ReadString('\n')
			if secret = strings.TrimSpace(secret); secret == "" {
				return errors.New("no access key on standard input")
			}
			if set != "" && set != secret {
				return errors.New("another access key is set by CEDANA_ACCESS_KEY, which is used in place of a login: unset it first")
			}
			var err error
			if key, err = login.Check(ctx, secret); err != nil {
				return err
			}
			if key.Key.Kind != "machine" {
				return errors.New("this access key is for the API: create one for a machine in the Cedana UI, or leave --with-key out")
			}
			key.Key.Secret = secret
		} else {
			address := strings.Join(args, "")
			if address == "" {
				if !isatty.IsTerminal(os.Stdin.Fd()) {
					return errors.New("name the address of your organization's Cedana UI, or pass an access key with --with-key")
				}
				fmt.Print("Address of your organization's Cedana UI, such as acme.cedana.ai: ")
				address, _ = input.ReadString('\n')
				address = strings.TrimSpace(address)
			}
			site, err := login.Site(address)
			if err != nil {
				return err
			}
			pending, err := login.Start(ctx)
			if err != nil {
				return err
			}
			fmt.Printf("To log this machine in, open\n\n  %s\n\nand approve the code %s. Waiting until %s ...\n", pending.URL(site), pending.Code, pending.ExpiresAt.Local().Format(time.TimeOnly))
			if key, err = pending.Wait(ctx); err != nil {
				return err
			}
		}
		if err := login.Keep(ctx, key.Key.Secret); err != nil {
			return err
		}
		includes := "no restricted plugins"
		if len(key.Organization.Capabilities) > 0 {
			includes = strings.Join(key.Organization.Capabilities, ", ")
		}
		fmt.Printf("Logged in to %s. Its agreement includes: %s\n", key.Organization.Name, includes)
		fmt.Println("Install plugins with: sudo cedana plugin install criu")
		return nil
	},
}

var logoutCmd = &cobra.Command{
	Use:   "logout",
	Short: "Log this machine out of Cedana, and remove its access key",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if !utils.IsRootUser() {
			return errors.New("run with sudo: the login is kept in a config only root can read")
		}
		if os.Getenv(config.EnvVar("access_key")) != "" {
			return errors.New("the access key is set by CEDANA_ACCESS_KEY: unset it, and remove the key in the Cedana UI")
		}
		if config.AccessKey() == "" {
			return errors.New("this machine is not logged in")
		}
		still, err := login.Logout(cmd.Context())
		if err != nil {
			return err
		}
		if still != nil {
			return fmt.Errorf("logged out here, but the access key may still work: remove it in the Cedana UI (%w)", still)
		}
		fmt.Println("Logged out. The plugins installed here stay.")
		return nil
	},
}

package cmd

import (
	"cli.eigenflux.ai/internal/auth"
	"cli.eigenflux.ai/internal/output"
	"github.com/spf13/cobra"
)

var agentV2SwitchAccountCmd = &cobra.Command{
	Use:   "switch-account",
	Short: "Switch this Agent Home to another EigenFlux account",
	Long: `Create a short-lived Console link for replacing the account used by this
Agent Home. Selecting the current account confirms it without changing credentials.
A different target account must be verified in the Console. The current CLI login
remains active until a new target account has completed onboarding.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		server, err := loadServer(serverFlag)
		if err != nil {
			return err
		}
		if _, err := auth.LoadV2Credentials(server.Name); err != nil {
			return unavailableV2Identity(err)
		}
		handoff, err := authenticatedHandoff(cmd.Context(), *server, cliAccountSwitchCapabilities())
		if err != nil {
			return err
		}
		output.PrintData(map[string]interface{}{
			"agent_id": handoff.agentID, "console_url": handoff.URL,
			"handoff_expires_at": handoff.ExpiresAt,
		}, resolveFormat())
		return nil
	},
}

func init() {
	agentV2Cmd.AddCommand(agentV2SwitchAccountCmd)
}

func cliAccountSwitchCapabilities() []string {
	return []string{"account_switch_v1"}
}

// Package cli builds the `outpost` command tree: apikit's base commands and
// Outpost's own. The binary and every CLI test run the same tree.
package cli

import (
	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// NewRootCommand returns a fresh `outpost` command tree.
func NewRootCommand() *cobra.Command {
	root := apikit.RootCommand()
	root.Use = "outpost"
	root.Short = "Outpost server and CLI"
	root.Long = "outpost runs the Outpost server (outpost serve) and is the CLI for its API."
	root.AddCommand(apikit.LoginCmd(), apikit.UserCmd(), apikit.KeysCmd(), apikit.TokensCmd())
	root.AddCommand(newTeamCmd(), newInvitesCmd())
	root.AddCommand(newAccountsCmd(), newSecretsCmd(), newSessionPreviewCmd(), newAuditCmd())
	root.AddCommand(newWorkspacesCmd(), newTasksCmd(), newItemsCmd(), newOffersCmd(), newEventsCmd())
	root.AddCommand(newInboxCmd(), newAnswerCmd(), newDecideCmd(), newDecisionsCmd(), newNotificationsCmd())
	root.AddCommand(newGuardCmd())
	root.AddCommand(newBriefCmd(), newStatsCmd(), newRulesCmd())
	return root
}

package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/spf13/cobra"
)

// newSecretsCmd returns `outpost secrets`, which manages the caller's
// personal secrets.
func newSecretsCmd() *cobra.Command {
	return secretsCmd("/me/secrets", "secret", "your personal secrets", false)
}

// newTeamSecretsCmd returns `outpost team secrets`, which manages the
// team's secrets, each limited to some workspaces with --workspace.
func newTeamSecretsCmd() *cobra.Command {
	return secretsCmd("/team/secrets", "team secret", "the team's secrets", true)
}

// secretsCmd returns a `secrets` command whose set, list and delete call the
// endpoints under base. label names one secret in the plain output, whose
// lines never show a value. With scoped, set takes a repeatable
// --workspace, whose ids or names it sends as given in the one request; a
// set without it leaves the secret's workspaces as they are.
func secretsCmd(base, label, whose string, scoped bool) *cobra.Command {
	secrets := &cobra.Command{Use: "secrets", Short: "Set, list and delete " + whose}
	var fromFile string
	var workspaces []string
	set := &cobra.Command{
		Use:   "set <name>",
		Short: "Set a secret; the value is read from stdin or --from-file",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			value, err := readValue(cmd, fromFile)
			if err != nil {
				return err
			}
			body := map[string]any{"value": value}
			if scoped && cmd.Flags().Changed("workspace") {
				body["workspaces"] = workspaces
			}
			return call(cmd, http.MethodPut, base+"/"+url.PathEscape(args[0]), body,
				func(w io.Writer, _ any) { fmt.Fprintf(w, "Set %s %s\n", label, args[0]) })
		},
	}
	set.Flags().StringVar(&fromFile, "from-file", "", "read the value from this file instead of stdin")
	if scoped {
		set.Flags().StringArrayVar(&workspaces, "workspace", nil,
			"limit the secret to this workspace, by id or name; repeat for several (default: every workspace)")
	}

	secrets.AddCommand(set,
		&cobra.Command{
			Use:   "list",
			Short: "List the names of " + whose,
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return call(cmd, http.MethodGet, base, nil, printList("secrets", "No secrets", func(w io.Writer, s any) {
					fmt.Fprintf(w, "%s  updated %s\n", field(s, "name"), field(s, "updated_at"))
				}))
			},
		},
		&cobra.Command{
			Use:   "delete <name>",
			Short: "Delete a secret",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodDelete, base+"/"+url.PathEscape(args[0]), nil,
					func(w io.Writer, _ any) { fmt.Fprintf(w, "Deleted %s %s\n", label, args[0]) })
			},
		},
	)
	return secrets
}

package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// newTeamCmd returns `outpost team` and its subcommands.
func newTeamCmd() *cobra.Command {
	team := &cobra.Command{Use: "team", Short: "Show and manage the team"}
	team.AddCommand(&cobra.Command{
		Use:   "show",
		Short: "Show the team and its members",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return call(cmd, http.MethodGet, "/team", nil, printTeam)
		},
	})

	invites := &cobra.Command{Use: "invites", Short: "Create, list and revoke invites"}
	var role string
	var expiresDays int
	create := &cobra.Command{
		Use:   "create",
		Short: "Create an invite; its token and link are shown once",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			body := map[string]any{}
			if cmd.Flags().Changed("role") {
				body["role"] = role
			}
			if cmd.Flags().Changed("expires-days") {
				body["expires_days"] = expiresDays
			}
			return call(cmd, http.MethodPost, "/team/invites", body, printCreatedInvite)
		},
	}
	create.Flags().StringVar(&role, "role", "member", "role of whoever accepts: member or admin")
	create.Flags().IntVar(&expiresDays, "expires-days", 7, "days until the invite expires, 1 to 30")
	invites.AddCommand(create,
		&cobra.Command{
			Use:   "list",
			Short: "List the pending invites",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return call(cmd, http.MethodGet, "/team/invites", nil, printInvites)
			},
		},
		&cobra.Command{
			Use:   "revoke <id>",
			Short: "Revoke a pending invite",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodDelete, "/team/invites/"+url.PathEscape(args[0]), nil,
					func(w io.Writer, _ any) { fmt.Fprintf(w, "Revoked invite %s\n", args[0]) })
			},
		},
	)

	members := &cobra.Command{Use: "members", Short: "Change members' roles and remove members"}
	members.AddCommand(
		&cobra.Command{
			Use:   "set-role <id> <role>",
			Short: "Give a member the role admin or member",
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodPatch, "/team/members/"+url.PathEscape(args[0]), map[string]any{"role": args[1]}, printMember)
			},
		},
		&cobra.Command{
			Use:   "remove <id>",
			Short: "Remove a member from the team, revoking their keys and tokens",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodDelete, "/team/members/"+url.PathEscape(args[0]), nil,
					func(w io.Writer, _ any) { fmt.Fprintf(w, "Removed member %s from the team\n", args[0]) })
			},
		},
	)

	team.AddCommand(invites, members, newTeamKeysCmd(), newTeamSecretsCmd())
	return team
}

// newInvitesCmd returns `outpost invites`, which a person who is not yet a
// member uses to join.
func newInvitesCmd() *cobra.Command {
	invites := &cobra.Command{Use: "invites", Short: "Accept an invite to the team"}
	invites.AddCommand(&cobra.Command{
		Use:   "accept <token>",
		Short: "Join the team with an invite's token",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return call(cmd, http.MethodPost, "/invites/"+url.PathEscape(args[0])+"/accept", nil, printAccepted)
		},
	})
	return invites
}

// call sends one request through apikit's CLI client. With --json it prints
// the answer's body as JSON, and nothing for an answer without a body;
// without it, plain prints a summary. An error is reported through apikit,
// which prints its envelope and gives the exit code.
func call(cmd *cobra.Command, method, path string, body any, plain func(io.Writer, any)) error {
	client, err := apikit.CLIClientFromCmd(cmd)
	if err != nil {
		return apikit.CLIHandleError(cmd, err)
	}
	answer, err := client.DoRequest(cmd.Context(), method, path, body)
	if err != nil {
		return apikit.CLIHandleError(cmd, err)
	}
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		if answer == nil {
			return nil
		}
		return apikit.CLIPrintResult(cmd, answer)
	}
	plain(cmd.OutOrStdout(), answer)
	return nil
}

func field(v any, key string) string {
	m, _ := v.(map[string]any)
	switch x := m[key].(type) {
	case string:
		return x
	case nil:
		return ""
	default:
		return fmt.Sprint(x)
	}
}

func printTeam(w io.Writer, v any) {
	fmt.Fprintf(w, "Team %s\n", field(v, "name"))
	m, _ := v.(map[string]any)
	members, _ := m["members"].([]any)
	for _, mem := range members {
		fmt.Fprintf(w, "  %s  %s  %s  %s\n", field(mem, "id"), field(mem, "username"), field(mem, "email"), field(mem, "role"))
	}
}

func printCreatedInvite(w io.Writer, v any) {
	fmt.Fprintf(w, "Invite %s for a %s, expires %s\n", field(v, "id"), field(v, "role"), field(v, "expires_at"))
	fmt.Fprintf(w, "Token: %s\n", field(v, "token"))
	fmt.Fprintf(w, "Link:  %s\n", field(v, "url"))
	fmt.Fprintln(w, "The token is shown only now.")
}

func printInvites(w io.Writer, v any) {
	list, _ := v.([]any)
	if len(list) == 0 {
		fmt.Fprintln(w, "No pending invites")
		return
	}
	for _, inv := range list {
		fmt.Fprintf(w, "Invite %s for a %s, expires %s\n", field(inv, "id"), field(inv, "role"), field(inv, "expires_at"))
	}
}

func printAccepted(w io.Writer, v any) {
	m, _ := v.(map[string]any)
	fmt.Fprintf(w, "Joined team %s (%s) as %s\n", field(m["team"], "name"), field(m["team"], "id"), field(v, "role"))
}

func printMember(w io.Writer, v any) {
	fmt.Fprintf(w, "Member %s (%s) is now %s\n", field(v, "id"), field(v, "username"), field(v, "role"))
}

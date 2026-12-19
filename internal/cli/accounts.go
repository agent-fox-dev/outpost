package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// newAccountsCmd returns `outpost accounts`, which manages the caller's own
// agent accounts.
func newAccountsCmd() *cobra.Command {
	accounts := &cobra.Command{Use: "accounts", Short: "Connect, list and remove your agent accounts"}
	var agent, kind, name, fromFile string
	add := &cobra.Command{
		Use:   "add",
		Short: "Connect an agent account; the credential is read from stdin or --from-file",
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			credential, err := readValue(cmd, fromFile)
			if err != nil {
				return err
			}
			body := map[string]any{"agent": agent, "kind": kind, "name": name, "credential": credential}
			return call(cmd, http.MethodPost, "/me/accounts", body, func(w io.Writer, v any) {
				fmt.Fprintf(w, "Connected account %s\n", describeAccount(v))
			})
		},
	}
	add.Flags().StringVar(&agent, "agent", "", "agent the account is for: claude-code or codex")
	add.Flags().StringVar(&kind, "kind", "", "kind of account: subscription or api_key")
	add.Flags().StringVar(&name, "name", "", "a name for the account, 1 to 64 characters")
	add.Flags().StringVar(&fromFile, "from-file", "", "read the credential from this file instead of stdin")

	accounts.AddCommand(add)
	accounts.AddCommand(listAndRemoveCmds(accountCmds{
		base: "/me/accounts", key: "accounts", label: "account", since: "connected",
		listShort: "List your agent accounts", removeShort: "Remove one of your agent accounts",
	})...)
	return accounts
}

// newTeamKeysCmd returns `outpost team keys`, which manages the team's API
// keys for agents.
func newTeamKeysCmd() *cobra.Command {
	keys := &cobra.Command{Use: "keys", Short: "Add, list and remove the team's API keys for agents"}
	var agent, name, fromFile string
	add := &cobra.Command{
		Use:   "add",
		Short: "Add a team API key; the key is read from stdin or --from-file",
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			credential, err := readValue(cmd, fromFile)
			if err != nil {
				return err
			}
			body := map[string]any{"agent": agent, "name": name, "credential": credential}
			return call(cmd, http.MethodPost, "/team/keys", body, func(w io.Writer, v any) {
				fmt.Fprintf(w, "Added team key %s\n", describeAccount(v))
			})
		},
	}
	add.Flags().StringVar(&agent, "agent", "", "agent the key is for: claude-code or codex")
	add.Flags().StringVar(&name, "name", "", "a name for the key, 1 to 64 characters")
	add.Flags().StringVar(&fromFile, "from-file", "", "read the key from this file instead of stdin")

	keys.AddCommand(add)
	keys.AddCommand(listAndRemoveCmds(accountCmds{
		base: "/team/keys", key: "keys", label: "team key", since: "added",
		listShort: "List the team's API keys", removeShort: "Remove a team API key",
	})...)
	return keys
}

// accountCmds describes the list and remove commands of accounts or team
// keys: base is the list's endpoint and the parent of each one's, key the
// answer's list, label names one in the plain output, and since is the word
// before the time it was created.
type accountCmds struct {
	base, key, label, since string
	listShort, removeShort  string
}

// listAndRemoveCmds returns the list and remove commands the description
// names. Their plain output never shows a credential.
func listAndRemoveCmds(a accountCmds) []*cobra.Command {
	return []*cobra.Command{
		{
			Use:   "list",
			Short: a.listShort,
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return call(cmd, http.MethodGet, a.base, nil, printList(a.key, "No "+a.label+"s", func(w io.Writer, v any) {
					fmt.Fprintf(w, "%s  %s %s\n", describeAccount(v), a.since, field(v, "created_at"))
				}))
			},
		},
		{
			Use:   "remove <id>",
			Short: a.removeShort,
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodDelete, a.base+"/"+url.PathEscape(args[0]), nil,
					func(w io.Writer, _ any) { fmt.Fprintf(w, "Removed %s %s\n", a.label, args[0]) })
			},
		},
	}
}

// newSessionPreviewCmd returns `outpost session-preview`, which shows the
// account and the secrets the caller's session for an agent, in a
// workspace when --workspace names one, would receive.
func newSessionPreviewCmd() *cobra.Command {
	var agent, workspace string
	preview := &cobra.Command{
		Use:   "session-preview",
		Short: "Show the account and the secret names your session for an agent would receive",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			query := url.Values{"agent": {agent}}
			if workspace != "" {
				query.Set("workspace", workspace)
			}
			return call(cmd, http.MethodGet, "/me/session-preview?"+query.Encode(), nil, printPreview)
		},
	}
	preview.Flags().StringVar(&agent, "agent", "", "agent of the session: claude-code or codex")
	preview.Flags().StringVar(&workspace, "workspace", "", "workspace of the session, by id or name; none for a session in no workspace")
	return preview
}

// readValue reads a credential or secret value from the file when one is
// named, else from the command's standard input, and removes one trailing
// "\n" or "\r\n". An empty value is refused with exit code 2, before any
// request is sent.
func readValue(cmd *cobra.Command, file string) (string, error) {
	var raw []byte
	var err error
	if file != "" {
		raw, err = os.ReadFile(file)
	} else {
		raw, err = io.ReadAll(cmd.InOrStdin())
	}
	if err != nil {
		return "", apikit.NewCLIError(2, err.Error())
	}
	value := string(raw)
	if v, ok := strings.CutSuffix(value, "\r\n"); ok {
		value = v
	} else {
		value = strings.TrimSuffix(value, "\n")
	}
	if value == "" {
		if file != "" {
			return "", apikit.NewCLIError(2, file+": empty file")
		}
		return "", apikit.NewCLIError(2, "no value on stdin")
	}
	return value, nil
}

// describeAccount names an account or team key: id, agent, kind and name.
// An answer never holds a credential, and this prints none.
func describeAccount(v any) string {
	return fmt.Sprintf("%s  %s  %s  %s", field(v, "id"), field(v, "agent"), field(v, "kind"), field(v, "name"))
}

// printList prints one line per element of the answer's list under key, or
// none when it is empty.
func printList(key, none string, line func(io.Writer, any)) func(io.Writer, any) {
	return func(w io.Writer, v any) {
		m, _ := v.(map[string]any)
		list, _ := m[key].([]any)
		if len(list) == 0 {
			fmt.Fprintln(w, none)
			return
		}
		for _, item := range list {
			line(w, item)
		}
	}
}

func printPreview(w io.Writer, v any) {
	m, _ := v.(map[string]any)
	account := m["account"]
	fmt.Fprintf(w, "Account: %s (%s)\n", describeAccount(account), field(account, "source"))
	var names []string
	list, _ := m["secrets"].([]any)
	for _, n := range list {
		names = append(names, fmt.Sprint(n))
	}
	if len(names) == 0 {
		fmt.Fprintln(w, "Secrets: none")
		return
	}
	fmt.Fprintf(w, "Secrets: %s\n", strings.Join(names, ", "))
}

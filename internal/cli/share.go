package cli

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// msgNoTurn is the server's answer to a stop with no turn running, which
// takeover --stop goes on past.
const msgNoTurn = "no turn is running"

// newShareCmds returns the subcommands of `outpost tasks` that share a
// task, drive it and take it over by hand.
func newShareCmds() []*cobra.Command {
	return []*cobra.Command{
		newShareCmd(),
		newGrantCmd(),
		{
			Use:   "ungrant <n> <member>",
			Short: "Take the member's grant on task n away",
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodDelete, taskPath(args[0], "/grants/"+url.PathEscape(args[1])), nil, func(w io.Writer, _ any) {
					fmt.Fprintf(w, "task %s: %s has no grant\n", args[0], args[1])
				})
			},
		},
		{
			Use:   "note <n> <text>",
			Short: "Leave a note the agent gets at the start of task n's next session",
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodPost, taskPath(args[0], "/notes"), map[string]any{"text": args[1]}, func(w io.Writer, v any) {
					fmt.Fprintf(w, "note %s waits for the next session\n", field(v, "id"))
				})
			},
		},
		{
			Use:   "diff <n>",
			Short: "Show task n's changes against its base branch",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodGet, taskPath(args[0], "/diff"), nil, printDiff)
			},
		},
		{
			Use:   "comment <n> <path:line> <text>",
			Short: "Comment on a line of task n's diff; the agent gets it as a message",
			Args:  cobra.ExactArgs(3),
			RunE: func(cmd *cobra.Command, args []string) error {
				path, line, err := pathLine(args[1])
				if err != nil {
					return err
				}
				body := map[string]any{"path": path, "line": line, "text": args[2]}
				return call(cmd, http.MethodPost, taskPath(args[0], "/comments"), body, func(w io.Writer, v any) {
					fmt.Fprintf(w, "comment %s sent\n", field(v, "id"))
				})
			},
		},
		{
			Use:   "thread <n>",
			Short: "Show task n's notes, review comments and mentions, oldest first",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodGet, taskPath(args[0], "/thread"), nil, printThread)
			},
		},
		{
			Use:   "stop <n>",
			Short: "Stop task n's running turn",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodPost, taskPath(args[0], "/stop"), nil, func(w io.Writer, _ any) {
					fmt.Fprintf(w, "task %s stopped\n", args[0])
				})
			},
		},
		newTakeoverCmd(),
		{
			Use:   "resume <n>",
			Short: "Hand task n you took over back to its agent, at the branch's head",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodPost, taskPath(args[0], "/resume"), nil, func(w io.Writer, _ any) {
					fmt.Fprintf(w, "task %s resumed\n", args[0])
				})
			},
		},
	}
}

// newShareCmd returns `outpost tasks share`, which sets who of the team
// may watch or drive the task.
func newShareCmd() *cobra.Command {
	var general string
	share := &cobra.Command{
		Use:   "share <n>",
		Short: "Set the team's access to task n: private, team_watch or team_drive",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return call(cmd, http.MethodPut, taskPath(args[0], "/access"), map[string]any{"general": general}, func(w io.Writer, v any) {
				fmt.Fprintf(w, "task %s: general %s\n", args[0], field(v, "general"))
			})
		},
	}
	share.Flags().StringVar(&general, "general", "", "private, team_watch or team_drive")
	_ = share.MarkFlagRequired("general")
	return share
}

// newGrantCmd returns `outpost tasks grant`, which gives a member a role.
func newGrantCmd() *cobra.Command {
	var role string
	grant := &cobra.Command{
		Use:   "grant <n> <member>",
		Short: "Give a member, by username or id, a role on task n: watcher or driver",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return call(cmd, http.MethodPut, taskPath(args[0], "/grants/"+url.PathEscape(args[1])), map[string]any{"role": role},
				func(w io.Writer, _ any) { fmt.Fprintf(w, "task %s: %s is %s\n", args[0], args[1], role) })
		},
	}
	grant.Flags().StringVar(&role, "role", "", "watcher or driver")
	_ = grant.MarkFlagRequired("role")
	return grant
}

// newTakeoverCmd returns `outpost tasks takeover`, which pushes the task's
// work and holds it for the caller; with --stop it stops a running turn
// first.
func newTakeoverCmd() *cobra.Command {
	var stop bool
	takeover := &cobra.Command{
		Use:   "takeover <n>",
		Short: "Take task n over by hand: its work is pushed to its branch and the agent waits for resume",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if stop {
				if err := stopTurn(cmd, args[0]); err != nil {
					return err
				}
			}
			return call(cmd, http.MethodPost, taskPath(args[0], "/takeover"), nil, func(w io.Writer, v any) {
				fmt.Fprintf(w, "Took task %s over at %s; its agent waits until you run outpost tasks resume %s\n", args[0], field(v, "head"), args[0])
				fmt.Fprintf(w, "Push your work with: git push %s HEAD:%s\n", field(v, "remote"), field(v, "branch"))
			})
		},
	}
	takeover.Flags().BoolVar(&stop, "stop", false, "stop a running turn first")
	return takeover
}

// stopTurn stops task n's turn, going on when none is running.
func stopTurn(cmd *cobra.Command, n string) error {
	client, err := apikit.CLIClientFromCmd(cmd)
	if err != nil {
		return apikit.CLIHandleError(cmd, err)
	}
	_, err = client.DoRequest(cmd.Context(), http.MethodPost, taskPath(n, "/stop"), nil)
	var cliErr *apikit.CLIError
	if err != nil && !(errors.As(err, &cliErr) && cliErr.ErrorCode() == http.StatusConflict && cliErr.ErrorMessage() == msgNoTurn) {
		return apikit.CLIHandleError(cmd, err)
	}
	return nil
}

// pathLine splits "path:line" at its last colon; anything else is a usage
// error.
func pathLine(arg string) (string, int, error) {
	i := strings.LastIndex(arg, ":")
	if i <= 0 {
		return "", 0, apikit.NewCLIError(2, fmt.Sprintf("%q is not PATH:LINE", arg))
	}
	line, err := strconv.Atoi(arg[i+1:])
	if err != nil {
		return "", 0, apikit.NewCLIError(2, fmt.Sprintf("%q is not PATH:LINE", arg))
	}
	return arg[:i], line, nil
}

// printDiff prints the diff's patch, or what it is against when it has
// none.
func printDiff(w io.Writer, v any) {
	patch := field(v, "patch")
	if patch == "" {
		fmt.Fprintf(w, "No changes from %s\n", field(v, "base"))
		return
	}
	fmt.Fprint(w, patch)
	if !strings.HasSuffix(patch, "\n") {
		fmt.Fprintln(w)
	}
	if m, _ := v.(map[string]any); m["truncated"] == true {
		fmt.Fprintln(w, "(the patch was cut at 1 MiB)")
	}
}

// printThread prints the thread one entry a line: '<time> <username>
// <type>: <text>'.
func printThread(w io.Writer, v any) {
	m, _ := v.(map[string]any)
	entries, _ := m["entries"].([]any)
	if len(entries) == 0 {
		fmt.Fprintln(w, "No notes, comments or mentions")
		return
	}
	for _, e := range entries {
		em, _ := e.(map[string]any)
		fmt.Fprintf(w, "%s %s %s: %s\n", field(e, "created_at"), field(em["author"], "username"), field(e, "type"),
			strings.ReplaceAll(field(e, "text"), "\n", " "))
	}
}

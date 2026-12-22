package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// newTasksCmd returns `outpost tasks` and its subcommands. A task is named
// by its number, sent as given as the path segment the server reads, so
// every command sends one request.
func newTasksCmd() *cobra.Command {
	tasks := &cobra.Command{Use: "tasks", Short: "Create and drive your agent tasks"}
	tasks.AddCommand(
		newCreateTaskCmd(),
		newListTasksCmd(),
		newPromoteTaskCmd(),
		&cobra.Command{
			Use:   "show <n>",
			Short: "Show task n: its state, branch, agent and the scripts its last start ran",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodGet, taskPath(args[0], ""), nil, printTask("Task"))
			},
		},
		newSendCmd(),
		&cobra.Command{
			Use:   "withdraw <n> <message id>",
			Short: "Withdraw a message of yours still queued for task n",
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodDelete, taskPath(args[0], "/messages/"+url.PathEscape(args[1])), nil,
					func(w io.Writer, _ any) { fmt.Fprintf(w, "Withdrew message %s from task %s\n", args[1], args[0]) })
			},
		},
		&cobra.Command{
			Use:   "retry <n>",
			Short: "Start failed task n's session again",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodPost, taskPath(args[0], "/retry"), nil, func(w io.Writer, _ any) {
					fmt.Fprintf(w, "Retrying task %s: its session starts again once a container may run\n", args[0])
				})
			},
		},
		&cobra.Command{
			Use:   "setup <n>",
			Short: "Run the repository's .agents/setup again in task n's container",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodPost, taskPath(args[0], "/setup"), nil, func(w io.Writer, _ any) {
					fmt.Fprintf(w, "Running .agents/setup again in task %s; its outcome goes to the transcript\n", args[0])
				})
			},
		},
		&cobra.Command{
			Use:   "archive <n>",
			Short: "Archive task n: stop its container and keep its record",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodPost, taskPath(args[0], "/archive"), nil, printTask("Archived task"))
			},
		},
		newTranscriptCmd(),
		newOfferCmd("task", taskPath),
		newReassignCmd(),
	)
	tasks.AddCommand(newWaitCmds()...)
	tasks.AddCommand(newShareCmds()...)
	return tasks
}

// newListTasksCmd returns `outpost tasks list`; with --shared it lists the
// tasks others shared with the caller, each with the caller's role.
func newListTasksCmd() *cobra.Command {
	var shared bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List your tasks, newest first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if shared {
				return call(cmd, http.MethodGet, "/tasks?shared=true", nil, printList("tasks", "No tasks shared with you", printSharedLine))
			}
			return call(cmd, http.MethodGet, "/tasks", nil, printList("tasks", "No tasks", printTaskLine))
		},
	}
	list.Flags().BoolVar(&shared, "shared", false, "list the tasks shared with you, with your role")
	return list
}

// printSharedLine prints a shared task as printTaskLine does, then the
// caller's role.
func printSharedLine(w io.Writer, v any) {
	var line strings.Builder
	printTaskLine(&line, v)
	fmt.Fprintf(w, "%s  %s\n", strings.TrimSuffix(line.String(), "\n"), field(v, "role"))
}

// taskPath is the API path of task n, followed by rest.
func taskPath(n, rest string) string { return "/tasks/" + url.PathEscape(n) + rest }

// newCreateTaskCmd returns `outpost tasks create`, which sends only the
// flags given, and the prompt from --prompt, else from standard input.
func newCreateTaskCmd() *cobra.Command {
	var workspace, base, agentName, model, title, prompt, mode, forMember string
	create := &cobra.Command{
		Use:   "create",
		Short: "Create a task and start its session; the prompt is read from --prompt or stdin",
		Long: "Create a task in a workspace and start its agent's session on the branch outpost/<n>.\n" +
			"The prompt is --prompt, else standard input without one trailing line break.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			body := map[string]any{}
			flags := cmd.Flags()
			for _, f := range []struct {
				flag, key, value string
			}{
				{"workspace", "workspace", workspace},
				{"base", "base_branch", base},
				{"agent", "agent", agentName},
				{"model", "model", model},
				{"title", "title", title},
				{"prompt", "prompt", prompt},
				{"mode", "mode", mode},
				{"for", "for", forMember},
			} {
				if flags.Changed(f.flag) {
					body[f.key] = f.value
				}
			}
			if !flags.Changed("prompt") {
				text, err := readPrompt(cmd)
				if err != nil {
					return err
				}
				body["prompt"] = text
			}
			return call(cmd, http.MethodPost, "/tasks", body, printTask("Created task"))
		},
	}
	f := create.Flags()
	f.StringVar(&workspace, "workspace", "", "the workspace's id or name")
	f.StringVar(&base, "base", "", "the branch the task starts from (default the workspace's default branch)")
	f.StringVar(&agentName, "agent", "", "the agent: claude-code or codex")
	f.StringVar(&model, "model", "", "the model the agent runs")
	f.StringVar(&title, "title", "", "the task's title (default the prompt's first line)")
	f.StringVar(&prompt, "prompt", "", "the task's first message; read from stdin when absent")
	f.StringVar(&mode, "mode", "", "the permission mode: auto, where a reviewer and you check risky actions, or full (default auto)")
	f.StringVar(&forMember, "for", "", "create the task for this member, offered to them; it starts once they accept")
	return create
}

// readPrompt reads the prompt from the command's standard input and
// removes one trailing "\n" or "\r\n". An empty prompt is refused with
// exit code 2, before any request.
func readPrompt(cmd *cobra.Command) (string, error) {
	raw, err := io.ReadAll(cmd.InOrStdin())
	if err != nil {
		return "", apikit.NewCLIError(2, err.Error())
	}
	text := string(raw)
	if v, ok := strings.CutSuffix(text, "\r\n"); ok {
		text = v
	} else {
		text = strings.TrimSuffix(text, "\n")
	}
	if text == "" {
		return "", apikit.NewCLIError(2, "no prompt on stdin")
	}
	return text, nil
}

// newSendCmd returns `outpost tasks send`.
func newSendCmd() *cobra.Command {
	var steer bool
	send := &cobra.Command{
		Use:   "send <n> <text>",
		Short: "Send a message to task n's agent: the next turn's, or with --steer the current turn's",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			body := map[string]any{"text": args[1]}
			if steer {
				body["mode"] = "steer"
			}
			return call(cmd, http.MethodPost, taskPath(args[0], "/messages"), body, func(w io.Writer, v any) {
				fmt.Fprintf(w, "Sent message %s to task %s: %s\n", field(v, "id"), args[0], field(v, "state"))
			})
		},
	}
	send.Flags().BoolVar(&steer, "steer", false, "deliver the message to the agent during its current turn")
	return send
}

// newTranscriptCmd returns `outpost tasks transcript`, which reads one page
// of the transcript and says how to read the next.
func newTranscriptCmd() *cobra.Command {
	var after, limit int
	transcript := &cobra.Command{
		Use:   "transcript <n>",
		Short: "Show a page of task n's transcript",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			query := url.Values{}
			if cmd.Flags().Changed("after") {
				query.Set("after", strconv.Itoa(after))
			}
			if cmd.Flags().Changed("limit") {
				query.Set("limit", strconv.Itoa(limit))
			}
			path := taskPath(args[0], "/transcript")
			if len(query) > 0 {
				path += "?" + query.Encode()
			}
			return call(cmd, http.MethodGet, path, nil, printTranscript(args[0]))
		},
	}
	transcript.Flags().IntVar(&after, "after", 0, "show the events after this sequence number")
	transcript.Flags().IntVar(&limit, "limit", 200, "show at most this many events, 1 to 500")
	return transcript
}

// printTaskLine prints a task on one line: number, state, workspace,
// branch, agent and model, and title.
func printTaskLine(w io.Writer, v any) {
	m, _ := v.(map[string]any)
	fmt.Fprintf(w, "%s  %s  %s  %s  %s %s  %s\n", field(v, "number"), field(v, "state"), field(m["workspace"], "name"),
		field(v, "branch"), field(v, "agent"), field(v, "model"), field(v, "title"))
}

// printTask returns a printer of a task under a heading that starts with
// what.
func printTask(what string) func(io.Writer, any) {
	return func(w io.Writer, v any) {
		m, _ := v.(map[string]any)
		fmt.Fprintf(w, "%s %s: %s\n", what, field(v, "number"), field(v, "title"))
		state := field(v, "state")
		if failure := field(v, "failure"); failure != "" {
			state += ": " + firstLine(failure)
		}
		fmt.Fprintf(w, "  State:     %s\n", state)
		fmt.Fprintf(w, "  Workspace: %s, branch %s from %s\n", field(m["workspace"], "name"), field(v, "branch"), field(v, "base_branch"))
		fmt.Fprintf(w, "  Agent:     %s, model %s\n", field(v, "agent"), field(v, "model"))
		fmt.Fprintf(w, "  Created:   %s\n", field(v, "created_at"))
		if at := field(v, "archived_at"); at != "" {
			fmt.Fprintf(w, "  Archived:  %s\n", at)
		}
		if at := field(v, "files_deleted_at"); at != "" {
			fmt.Fprintf(w, "  Files deleted: %s\n", at)
		}
		scripts, _ := m["scripts"].([]any)
		for _, s := range scripts {
			fmt.Fprintf(w, "  Script:    .agents/%s, exit code %s\n", field(s, "name"), number(s, "exit_code"))
		}
	}
}

// printTranscript returns a printer of a page of task n's transcript: one
// event per line, its text's further lines indented, then the command
// that reads the next page when there is one.
func printTranscript(n string) func(io.Writer, any) {
	return func(w io.Writer, v any) {
		m, _ := v.(map[string]any)
		events, _ := m["events"].([]any)
		if len(events) == 0 {
			fmt.Fprintln(w, "No events")
		}
		for _, e := range events {
			text := strings.TrimRight(eventText(e), "\n")
			first, rest, _ := strings.Cut(text, "\n")
			fmt.Fprintf(w, "%s  %s  %s: %s\n", number(e, "seq"), field(e, "at"), field(e, "kind"), first)
			if rest != "" {
				fmt.Fprintf(w, "    %s\n", strings.ReplaceAll(rest, "\n", "\n    "))
			}
		}
		if next := number(v, "next_after"); next != "" {
			fmt.Fprintf(w, "More: outpost tasks transcript %s --after %s\n", n, next)
		}
	}
}

// eventText is what a transcript event says, by its kind.
func eventText(e any) string {
	m, _ := e.(map[string]any)
	data := m["data"]
	switch field(e, "kind") {
	case "user":
		if field(data, "mode") == "steer" {
			return "(steered) " + field(data, "text")
		}
		return field(data, "text")
	case "tool":
		if name := field(data, "name"); name != "" {
			d, _ := data.(map[string]any)
			input, _ := json.Marshal(d["input"])
			return name + " " + string(input)
		}
		out := field(data, "output")
		first, rest, _ := strings.Cut(strings.TrimRight(out, "\n"), "\n")
		text := fmt.Sprintf("output of %s: %s", field(data, "tool_use_id"), first)
		switch more := strings.Count(rest, "\n") + 1; {
		case rest == "":
		case more == 1:
			text += " (1 more line)"
		default:
			text += fmt.Sprintf(" (%d more lines)", more)
		}
		return text
	case "result":
		outcome := "done"
		if field(data, "is_error") == "true" {
			outcome = "error"
		}
		return fmt.Sprintf("%s (%s) after %s ms", outcome, field(data, "subtype"), number(data, "duration_ms"))
	case "script":
		text := fmt.Sprintf(".agents/%s exited %s", field(data, "name"), number(data, "exit_code"))
		if tail := field(data, "output_tail"); tail != "" {
			text += "\n" + tail
		}
		return text
	default:
		return field(data, "text")
	}
}

// number is the JSON number under key as an integer when it is one, ""
// when it is absent or null.
func number(v any, key string) string {
	m, _ := v.(map[string]any)
	if x, ok := m[key].(float64); ok {
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return field(v, key)
}

// newPromoteTaskCmd returns `outpost tasks promote`, which makes a work
// item of a task of yours, its text the task's conversation.
func newPromoteTaskCmd() *cobra.Command {
	var flags itemFlags
	var title string
	promote := &cobra.Command{
		Use:   "promote <n>",
		Short: "Make a work item of your task n, its text the task's conversation",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body := flags.body(cmd)
			if cmd.Flags().Changed("title") {
				body["title"] = title
			}
			return call(cmd, http.MethodPost, taskPath(args[0], "/promote"), body, printItem)
		},
	}
	flags.add(promote)
	promote.Flags().StringVar(&title, "title", "", "the item's title")
	return promote
}

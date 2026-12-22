package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

// The notification types, in the order the settings list them.
var notificationTypes = []string{"request", "decision", "answer", "workspace_red", "workspace_held", "checkin_failed"}

// newInboxCmd returns `outpost inbox`: what waits for the caller, and what
// the caller waits for.
func newInboxCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "inbox",
		Short: "Show the requests and decisions that need you, and those you wait on",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return call(cmd, http.MethodGet, "/me/inbox", nil, printInbox)
		},
	}
}

// printInbox prints one line per ask, '<id> <type> task <n>: <text>',
// under the headings Needs you and Waiting on; one waited on ends with
// the addressee.
func printInbox(w io.Writer, v any) {
	m, _ := v.(map[string]any)
	for _, section := range []struct{ key, heading string }{{"needs_you", "Needs you"}, {"waiting_on", "Waiting on"}} {
		fmt.Fprintln(w, section.heading)
		asks, _ := m[section.key].([]any)
		for _, a := range asks {
			where := "item " + field(a, "item_ref")
			if n := field(a, "task_number"); n != "" {
				where = "task " + n
			}
			line := fmt.Sprintf("%s %s %s: %s", field(a, "id"), field(a, "type"), where, field(a, "text"))
			if section.key == "waiting_on" {
				to, _ := a.(map[string]any)["to"]
				line += fmt.Sprintf(" (waiting on %s)", field(to, "username"))
			}
			fmt.Fprintln(w, line)
		}
	}
}

// newAnswerCmd returns `outpost answer <id> <answer>`, which answers a
// request.
func newAnswerCmd() *cobra.Command {
	var record string
	cmd := &cobra.Command{
		Use:   "answer <id> <answer>",
		Short: "Answer a request a task asked you",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			body := recordBody(cmd, map[string]any{"answer": args[1]}, record)
			return call(cmd, http.MethodPost, "/requests/"+url.PathEscape(args[0])+"/answer", body,
				func(w io.Writer, v any) {
					fmt.Fprintf(w, "answered %s\n", field(v, "id"))
					printRule(w, v)
				})
		},
	}
	cmd.Flags().StringVar(&record, "record", "", "also record the answer as a rule: adr, steering or decision")
	return cmd
}

// newDecideCmd returns `outpost decide <id> <option>`, which answers a
// decision.
func newDecideCmd() *cobra.Command {
	var comment, record string
	cmd := &cobra.Command{
		Use:   "decide <id> <option>",
		Short: "Answer a decision with one of its options",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			body := recordBody(cmd, map[string]any{"option": args[1]}, record)
			if cmd.Flags().Changed("comment") {
				body["comment"] = comment
			}
			return call(cmd, http.MethodPost, "/decisions/"+url.PathEscape(args[0])+"/answer", body,
				func(w io.Writer, v any) {
					fmt.Fprintf(w, "decided %s: %s\n", field(v, "id"), field(v, "option"))
					printRule(w, v)
				})
		},
	}
	cmd.Flags().StringVar(&comment, "comment", "", "a comment, at most 2000 characters")
	cmd.Flags().StringVar(&record, "record", "", "also record the answer as a rule: adr, steering or decision")
	return cmd
}

// newDecisionsCmd returns `outpost decisions show <id>`.
func newDecisionsCmd() *cobra.Command {
	decisions := &cobra.Command{Use: "decisions", Short: "Show decisions"}
	decisions.AddCommand(&cobra.Command{
		Use:   "show <id>",
		Short: "Show a decision addressed to you or of your task",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return call(cmd, http.MethodGet, "/decisions/"+url.PathEscape(args[0]), nil, printDecision)
		},
	})
	return decisions
}

// printDecision prints its title, then '<state> options: <a, b>'.
func printDecision(w io.Writer, v any) {
	fmt.Fprintln(w, field(v, "title"))
	fmt.Fprintf(w, "%s options: %s\n", field(v, "state"), strings.Join(stringList(v, "options"), ", "))
}

// newNotificationsCmd returns `outpost notifications show|set`.
func newNotificationsCmd() *cobra.Command {
	n := &cobra.Command{Use: "notifications", Short: "Show and change how you are notified"}
	n.AddCommand(&cobra.Command{
		Use:   "show",
		Short: "Show your notification settings",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return call(cmd, http.MethodGet, "/me/notifications", nil, printNotifications)
		},
	})
	var webhook string
	var types, on, off []string
	var noWebhook bool
	set := &cobra.Command{
		Use:   "set",
		Short: "Change your notification settings in one request",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			body := map[string]any{}
			browser := map[string]bool{}
			for _, t := range on {
				browser[t] = true
			}
			for _, t := range off {
				browser[t] = false
			}
			if len(browser) > 0 {
				body["browser"] = browser
			}
			switch {
			case noWebhook:
				body["webhook"] = nil
			case cmd.Flags().Changed("webhook") || cmd.Flags().Changed("types"):
				w := map[string]any{}
				if cmd.Flags().Changed("webhook") {
					w["url"] = webhook
				}
				if cmd.Flags().Changed("types") {
					w["types"] = types
				}
				body["webhook"] = w
			}
			return call(cmd, http.MethodPatch, "/me/notifications", body, printNotifications)
		},
	}
	f := set.Flags()
	f.StringVar(&webhook, "webhook", "", "the webhook's url; a new url answers its signing secret once")
	f.StringSliceVar(&types, "types", nil, "the types the webhook takes, comma-separated: "+strings.Join(notificationTypes, ","))
	f.BoolVar(&noWebhook, "no-webhook", false, "remove the webhook")
	f.StringSliceVar(&on, "browser-on", nil, "types the browser shows, comma-separated")
	f.StringSliceVar(&off, "browser-off", nil, "types the browser does not show, comma-separated")
	set.MarkFlagsMutuallyExclusive("no-webhook", "webhook")
	set.MarkFlagsMutuallyExclusive("no-webhook", "types")
	n.AddCommand(set)
	return n
}

// printNotifications prints '<type> browser on|off' for each type, then
// 'webhook <url> <types>' or 'webhook none', and a new secret.
func printNotifications(w io.Writer, v any) {
	m, _ := v.(map[string]any)
	browser, _ := m["browser"].(map[string]any)
	for _, t := range notificationTypes {
		state := "off"
		if on, _ := browser[t].(bool); on {
			state = "on"
		}
		fmt.Fprintf(w, "%s browser %s\n", t, state)
	}
	hook, ok := m["webhook"].(map[string]any)
	if !ok {
		fmt.Fprintln(w, "webhook none")
		return
	}
	fmt.Fprintf(w, "webhook %s %s\n", field(hook, "url"), strings.Join(stringList(hook, "types"), ","))
	if secret := field(hook, "secret"); secret != "" {
		fmt.Fprintf(w, "secret %s (shown once: it signs each delivery)\n", secret)
	}
}

// stringList is the string array at key of v.
func stringList(v any, key string) []string {
	m, _ := v.(map[string]any)
	raw, _ := m[key].([]any)
	out := make([]string, 0, len(raw))
	for _, x := range raw {
		out = append(out, fmt.Sprint(x))
	}
	return out
}

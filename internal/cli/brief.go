package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/spf13/cobra"
)

// newBriefCmd returns `outpost brief`, which prints the caller's brief
// over the last 24 hours, and `outpost brief set`.
func newBriefCmd() *cobra.Command {
	brief := &cobra.Command{
		Use:   "brief",
		Short: "Show what finished, what waits for you and what was spent in the last 24 hours",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return call(cmd, http.MethodGet, "/me/brief", nil, func(w io.Writer, v any) { fmt.Fprintln(w, field(v, "text")) })
		},
	}
	var at, tz string
	var off bool
	set := &cobra.Command{
		Use:   "set",
		Short: "Set the local time and zone of your daily brief, or turn it off",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			body := map[string]any{}
			if cmd.Flags().Changed("time") {
				body["time"] = at
			}
			if off {
				body["time"] = nil
			}
			if cmd.Flags().Changed("tz") {
				body["tz"] = tz
			}
			return call(cmd, http.MethodPatch, "/me/brief", body, printBriefSettings)
		},
	}
	set.Flags().StringVar(&at, "time", "", "the local time, HH:MM")
	set.Flags().StringVar(&tz, "tz", "", "the time zone, such as Europe/Berlin")
	set.Flags().BoolVar(&off, "off", false, "turn the brief off")
	set.MarkFlagsMutuallyExclusive("time", "off")
	brief.AddCommand(set)
	return brief
}

func printBriefSettings(w io.Writer, v any) {
	if field(v, "time") == "" {
		fmt.Fprintf(w, "brief off (%s)\n", field(v, "tz"))
		return
	}
	fmt.Fprintf(w, "brief at %s %s\n", field(v, "time"), field(v, "tz"))
}

// newStatsCmd returns `outpost stats [workspace] [--days n]`, the team's
// numbers over the last days.
func newStatsCmd() *cobra.Command {
	var days int
	cmd := &cobra.Command{
		Use:   "stats [workspace]",
		Short: "Show the team's numbers over the last days",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			query := ""
			if len(args) == 1 {
				query = "workspace=" + url.QueryEscape(args[0]) + "&"
			}
			query += "days=" + strconv.Itoa(days)
			return call(cmd, http.MethodGet, "/stats?"+query, nil, printStats)
		},
	}
	cmd.Flags().IntVar(&days, "days", 7, "how many days back, 1 to 90")
	return cmd
}

func printStats(w io.Writer, v any) {
	m, _ := v.(map[string]any)
	fmt.Fprintf(w, "tasks created: %d\ntasks finished: %d\n", count(m["tasks"], "created"), count(m["tasks"], "finished"))
	fmt.Fprintf(w, "items created: %d\nitems done: %d\nitems abandoned: %d\nitems reverted: %d\n",
		count(m["items"], "created"), count(m["items"], "done"), count(m["items"], "abandoned"), count(m["items"], "reverted"))
	fmt.Fprintf(w, "landings: %d\n", count(v, "landings"))
	fmt.Fprintf(w, "tokens: %d in, %d out\n", count(m["tokens"], "input"), count(m["tokens"], "output"))
	members, _ := m["by_member"].([]any)
	for _, mem := range members {
		tokens := mem.(map[string]any)["tokens"]
		fmt.Fprintf(w, "%s: %d tokens\n", field(mem.(map[string]any)["user"], "username"), count(tokens, "input")+count(tokens, "output"))
	}
}

// count is the whole number at the key of the JSON object v, 0 for none:
// JSON numbers decode as float64, which field would print in exponent
// form from a million on.
func count(v any, key string) int64 {
	m, _ := v.(map[string]any)
	n, _ := m[key].(float64)
	return int64(n)
}

// newRulesCmd returns `outpost rules land <id>`, which lands an approved
// rule again.
func newRulesCmd() *cobra.Command {
	rules := &cobra.Command{Use: "rules", Short: "Land the rules your answers recorded"}
	rules.AddCommand(&cobra.Command{
		Use:   "land <id>",
		Short: "Land an approved rule, or push a landed one again",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return call(cmd, http.MethodPost, "/rules/"+url.PathEscape(args[0])+"/land", nil,
				func(w io.Writer, v any) { fmt.Fprintf(w, "rule %s %s\n", field(v, "id"), field(v, "state")) })
		},
	})
	return rules
}

// printRule adds the line "rule <id>: <path>" for the rule an answer
// recorded, when it recorded one.
func printRule(w io.Writer, v any) {
	m, _ := v.(map[string]any)
	if rule, ok := m["rule"].(map[string]any); ok {
		fmt.Fprintf(w, "rule %s: %s\n", field(rule, "id"), field(rule, "path"))
	}
}

// recordBody adds {record: {form}} to an answer's body when --record is
// given.
func recordBody(cmd *cobra.Command, body map[string]any, form string) map[string]any {
	if cmd.Flags().Changed("record") {
		body["record"] = map[string]any{"form": form}
	}
	return body
}

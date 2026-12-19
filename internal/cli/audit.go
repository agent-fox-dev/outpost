package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/spf13/cobra"
)

// newAuditCmd returns `outpost audit`, which reads the team's audit log.
func newAuditCmd() *cobra.Command {
	var action, actor, since, until string
	var before, limit int64
	audit := &cobra.Command{
		Use:   "audit",
		Short: "Read the team's audit log, newest first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			query := url.Values{}
			for name, value := range map[string]string{"action": action, "actor": actor, "since": since, "until": until} {
				if cmd.Flags().Changed(name) {
					query.Set(name, value)
				}
			}
			for name, value := range map[string]int64{"before": before, "limit": limit} {
				if cmd.Flags().Changed(name) {
					query.Set(name, strconv.FormatInt(value, 10))
				}
			}
			path := "/team/audit"
			if len(query) > 0 {
				path += "?" + query.Encode()
			}
			return call(cmd, http.MethodGet, path, nil, printAudit)
		},
	}
	audit.Flags().StringVar(&action, "action", "", "only entries of this action, such as secret.set")
	audit.Flags().StringVar(&actor, "actor", "", "only entries made by this user id")
	audit.Flags().StringVar(&since, "since", "", "only entries at or after this RFC 3339 time")
	audit.Flags().StringVar(&until, "until", "", "only entries at or before this RFC 3339 time")
	audit.Flags().Int64Var(&before, "before", 0, "only entries older than this entry id, to read the next page")
	audit.Flags().Int64Var(&limit, "limit", 100, "how many entries to read, 1 to 500")
	return audit
}

func printAudit(w io.Writer, v any) {
	m, _ := v.(map[string]any)
	entries, _ := m["entries"].([]any)
	if len(entries) == 0 {
		fmt.Fprintln(w, "No entries")
	}
	for _, e := range entries {
		em, _ := e.(map[string]any)
		line := fmt.Sprintf("%s  %s  %s  %s  %s", entryID(em["id"]), field(e, "at"), party(em["actor"]), field(e, "action"), party(em["subject"]))
		if details, _ := em["details"].(map[string]any); len(details) > 0 {
			b, _ := json.Marshal(details)
			line += "  " + string(b)
		}
		fmt.Fprintln(w, line)
	}
	if next := entryID(m["next_before"]); next != "" {
		fmt.Fprintf(w, "More entries: --before %s\n", next)
	}
}

// entryID formats an entry id decoded from JSON, a number, as an integer;
// "" for null.
func entryID(v any) string {
	if f, ok := v.(float64); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// party names an entry's actor or subject as kind:id, or kind alone when it
// has no id (the admin token).
func party(v any) string {
	if id := field(v, "id"); id != "" {
		return field(v, "kind") + ":" + id
	}
	return field(v, "kind")
}

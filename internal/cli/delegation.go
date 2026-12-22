package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/spf13/cobra"
)

// newOfferCmd returns `outpost <tasks|items> offer <n> <member>`: the
// owner offers the work n to a member, who answers in their inbox.
func newOfferCmd(kind string, path func(n, rest string) string) *cobra.Command {
	return &cobra.Command{
		Use:   "offer <n> <member>",
		Short: fmt.Sprintf("Offer %s n to a member, by username or id; it is theirs once they accept", kind),
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return call(cmd, http.MethodPost, path(args[0], "/offer"), map[string]any{"to": args[1]}, func(w io.Writer, v any) {
				m, _ := v.(map[string]any)
				fmt.Fprintf(w, "offer %s sent to %s\n", field(v, "id"), field(m["to"], "username"))
			})
		},
	}
}

// newReassignCmd returns `outpost tasks reassign <n> <member>`: an Admin
// gives the task of a member who left to another member.
func newReassignCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "reassign <n> <member>",
		Short: "Give task n, whose owner left the team, to a member (Admin only)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return call(cmd, http.MethodPatch, taskPath(args[0], ""), map[string]any{"owner": args[1]}, func(w io.Writer, _ any) {
				fmt.Fprintf(w, "task %s is owned by %s\n", args[0], args[1])
			})
		},
	}
}

// newOffersCmd returns `outpost offers`, with withdraw.
func newOffersCmd() *cobra.Command {
	offers := &cobra.Command{Use: "offers", Short: "Take back offers of your work"}
	offers.AddCommand(&cobra.Command{
		Use:   "withdraw <id>",
		Short: "Withdraw an open offer you made",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return call(cmd, http.MethodPost, "/offers/"+url.PathEscape(args[0])+"/withdraw", nil, func(w io.Writer, _ any) {
				fmt.Fprintf(w, "offer %s withdrawn\n", args[0])
			})
		},
	})
	return offers
}

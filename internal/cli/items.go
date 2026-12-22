package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// newItemsCmd returns `outpost items` and its subcommands. An item is named
// by its number, sent as given as the path segment the server reads, so
// every command sends one request.
func newItemsCmd() *cobra.Command {
	items := &cobra.Command{Use: "items", Short: "Create work items and follow their planning"}
	items.AddCommand(
		newCreateItemCmd(),
		newImportItemCmd(),
		newListItemsCmd(),
		itemCmd("show <n>", "Show item n", http.MethodGet, ""),
		itemCmd("plan <n>", "Start planning new item n", http.MethodPost, "/plan"),
		itemCmd("pause <n>", "Pause item n: no session of it starts until it is resumed", http.MethodPost, "/pause"),
		itemCmd("resume <n>", "Resume paused item n", http.MethodPost, "/resume"),
		itemCmd("abandon <n>", "Abandon item n, cancelling its requests and decisions", http.MethodPost, "/abandon"),
		itemCmd("give-back <n>", "Give item n, taken over, back to Outpost", http.MethodPost, "/give-back"),
		newOfferCmd("item", itemPath),
		&cobra.Command{
			Use:   "implement <n>",
			Short: "Start implementing ready item n",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodPost, itemPath(args[0], "/implement"), nil, func(w io.Writer, v any) {
					fmt.Fprintf(w, "item %s %s\n", number(v, "number"), field(v, "state"))
				})
			},
		},
		&cobra.Command{
			Use:   "land <n>",
			Short: "Land item n now, or say which condition keeps it from landing",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodPost, itemPath(args[0], "/land"), nil, func(w io.Writer, v any) {
					fmt.Fprintf(w, "item %s %s\n", number(v, "number"), field(v, "state"))
				})
			},
		},
		&cobra.Command{
			Use:   "versions <n>",
			Short: "List item n's versions with their gate and review",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodGet, itemPath(args[0], "/versions"), nil, printVersions)
			},
		},
		&cobra.Command{
			Use:   "takeover <n>",
			Short: "Take item n over: its session stops and its branch is yours to push until give-back",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodPost, itemPath(args[0], "/takeover"), nil, func(w io.Writer, v any) {
					fmt.Fprintf(w, "git push %s HEAD:%s\n", field(v, "remote"), field(v, "branch"))
				})
			},
		},
		&cobra.Command{
			Use:   "reassign <n> <member>",
			Short: "Give item n to another member, by id or username (an Admin only)",
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodPatch, itemPath(args[0], ""), map[string]any{"owner": args[1]}, printItem)
			},
		},
		&cobra.Command{
			Use:   "note <n> <text>",
			Short: "Leave a note for item n's next session",
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodPost, itemPath(args[0], "/notes"), map[string]any{"text": args[1]}, func(w io.Writer, v any) {
					fmt.Fprintf(w, "Noted on item %s: %s (%s)\n", args[0], field(v, "id"), field(v, "state"))
				})
			},
		},
		&cobra.Command{
			Use:   "thread <n>",
			Short: "Show item n's notices and notes in order",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodGet, itemPath(args[0], "/thread"), nil, printItemThread)
			},
		},
	)
	return items
}

// itemPath is the API path of item n, followed by rest.
func itemPath(n, rest string) string { return "/items/" + url.PathEscape(n) + rest }

// itemCmd is a command sending one request about item n without a body,
// printing the item it answers.
func itemCmd(use, short, method, rest string) *cobra.Command {
	return &cobra.Command{
		Use: use, Short: short, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return call(cmd, method, itemPath(args[0], rest), nil, printItem)
		},
	}
}

// itemFlags are the flags of a new item: its kind and whether it is
// planned and its plan approved.
type itemFlags struct {
	kind                   string
	noPlan, noPlanApproval bool
}

func (f *itemFlags) add(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.kind, "kind", "", "feature, defect or change")
	cmd.Flags().BoolVar(&f.noPlan, "no-plan", false, "create the item new, without starting its planning")
	cmd.Flags().BoolVar(&f.noPlanApproval, "no-plan-approval", false, "make the plan ready without the owner's decision when the reviewer agrees")
}

// body is the request body of the flags given.
func (f *itemFlags) body(cmd *cobra.Command) map[string]any {
	body := map[string]any{}
	if cmd.Flags().Changed("kind") {
		body["kind"] = f.kind
	}
	if f.noPlan {
		body["plan"] = false
	}
	if f.noPlanApproval {
		body["plan_approval"] = false
	}
	return body
}

// newCreateItemCmd returns `outpost items create`: exactly one of
// --text-file, --issue and --package is the item's source.
func newCreateItemCmd() *cobra.Command {
	var flags itemFlags
	var title, textFile, pkg, forMember string
	var issue int64
	create := &cobra.Command{
		Use:   "create <workspace>",
		Short: "Create a work item from a text file, an issue of the hub or an active package",
		Long: "Create a work item on a workspace. Its source is exactly one of --text-file (with --title), --issue, an\n" +
			"issue of the workspace's hub, and --package, a package active on the default branch.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			given := 0
			for _, name := range []string{"text-file", "issue", "package"} {
				if cmd.Flags().Changed(name) {
					given++
				}
			}
			if given != 1 {
				return apikit.NewCLIError(2, "give exactly one of --text-file, --issue and --package")
			}
			body := flags.body(cmd)
			body["workspace"] = args[0]
			if cmd.Flags().Changed("title") {
				body["title"] = title
			}
			if cmd.Flags().Changed("for") {
				body["for"] = forMember
			}
			switch {
			case cmd.Flags().Changed("text-file"):
				text, err := os.ReadFile(textFile)
				if err != nil {
					return apikit.NewCLIError(2, err.Error())
				}
				body["text"] = string(text)
			case cmd.Flags().Changed("issue"):
				body["issue"] = issue
			default:
				body["package"] = pkg
			}
			return call(cmd, http.MethodPost, "/items", body, printItem)
		},
	}
	flags.add(create)
	f := create.Flags()
	f.StringVar(&title, "title", "", "the item's title, with --text-file")
	f.StringVar(&textFile, "text-file", "", "the file holding what the item asks for")
	f.Int64Var(&issue, "issue", 0, "the number of an issue of the workspace's hub")
	f.StringVar(&pkg, "package", "", "the number of a package active on the default branch")
	f.StringVar(&forMember, "for", "", "create the item for this member, offered to them; it plans once they accept")
	return create
}

// newImportItemCmd returns `outpost items import`.
func newImportItemCmd() *cobra.Command {
	var flags itemFlags
	imp := &cobra.Command{
		Use:   "import <workspace> <issue>",
		Short: "Create a work item from an issue of the workspace's hub",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			issue, err := strconv.ParseInt(args[1], 10, 64)
			if err != nil || issue < 1 {
				return apikit.NewCLIError(2, "the issue must be a number")
			}
			body := flags.body(cmd)
			body["workspace"], body["issue"] = args[0], issue
			return call(cmd, http.MethodPost, "/items", body, printItem)
		},
	}
	flags.add(imp)
	return imp
}

// newListItemsCmd returns `outpost items list`.
func newListItemsCmd() *cobra.Command {
	var state, workspace string
	var mine bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List the work items, newest first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			query := url.Values{}
			if state != "" {
				query.Set("state", state)
			}
			if workspace != "" {
				query.Set("workspace", workspace)
			}
			if mine {
				query.Set("mine", "true")
			}
			path := "/items"
			if len(query) > 0 {
				path += "?" + query.Encode()
			}
			return call(cmd, http.MethodGet, path, nil, func(w io.Writer, v any) {
				m, _ := v.(map[string]any)
				list, _ := m["items"].([]any)
				for _, it := range list {
					printItem(w, it)
				}
			})
		},
	}
	f := list.Flags()
	f.StringVar(&state, "state", "", "only items in this state")
	f.StringVar(&workspace, "workspace", "", "only items of this workspace, by id or name")
	f.BoolVar(&mine, "mine", false, "only your items")
	return list
}

// printItem prints an item as one line: its number, state and title, and
// its hold.
func printItem(w io.Writer, v any) {
	line := number(v, "number") + " " + field(v, "state") + " " + field(v, "title")
	if hold := field(v, "hold"); hold != "" {
		line += " (" + hold + ")"
	}
	fmt.Fprintln(w, line)
}

// printVersions prints an item's versions, one a line: its number, its
// head cut to 7 characters, its gate and its review.
func printVersions(w io.Writer, v any) {
	list, _ := v.([]any)
	for _, e := range list {
		sha := field(e, "sha")
		if len(sha) > 7 {
			sha = sha[:7]
		}
		fmt.Fprintf(w, "%s %s gate %s review %s\n", number(e, "version"), sha, field(e, "gate"), field(e, "review"))
	}
}

// printItemThread prints an item's thread, one entry a line.
func printItemThread(w io.Writer, v any) {
	m, _ := v.(map[string]any)
	entries, _ := m["entries"].([]any)
	for _, e := range entries {
		who := "Outpost"
		if author, _ := e.(map[string]any)["author"].(map[string]any); author != nil {
			who = field(author, "username")
		}
		fmt.Fprintf(w, "%s  %s %s: %s\n", field(e, "created_at"), field(e, "type"), who, field(e, "text"))
	}
}

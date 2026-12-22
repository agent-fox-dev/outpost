package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// healthGrace is how much longer than the health timeout register and
// recheck wait for their answer: the clone and the hub calls around the
// health command.
const healthGrace = 120 * time.Second

// newWorkspacesCmd returns `outpost workspaces` and its subcommands. A
// workspace named on the command line is sent as given, as the path
// segment the server resolves as an id, else as a name, so every command
// sends one request.
func newWorkspacesCmd() *cobra.Command {
	ws := &cobra.Command{Use: "workspaces", Short: "Register and look after the team's workspaces"}
	ws.AddCommand(
		newRegisterWorkspaceCmd(),
		&cobra.Command{
			Use:   "list",
			Short: "List the team's workspaces",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return call(cmd, http.MethodGet, "/workspaces", nil, printList("workspaces", "No workspaces", printWorkspaceLine))
			},
		},
		&cobra.Command{
			Use:   "show <workspace>",
			Short: "Show a workspace: its state, guarantee, capabilities and protected paths",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodGet, workspacePath(args[0], ""), nil, printWorkspace("Workspace"))
			},
		},
		newSetWorkspaceCmd(),
		newRecheckWorkspaceCmd(),
		newProtectCmd(),
		&cobra.Command{
			Use:   "unprotect <workspace> <glob>",
			Short: "Remove the rule Outpost wrote for a path pattern",
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				query := url.Values{"glob": {args[1]}}
				return call(cmd, http.MethodDelete, workspacePath(args[0], "/protected")+"?"+query.Encode(), nil,
					func(w io.Writer, _ any) {
						fmt.Fprintf(w, "Removed the protection of %s from workspace %s\n", args[1], args[0])
					})
			},
		},
		&cobra.Command{
			Use:   "issues <workspace>",
			Short: "List the open issues of a workspace's hub",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodGet, workspacePath(args[0], "/issues"), nil, printList("issues", "No open issues", func(w io.Writer, is any) {
					fmt.Fprintf(w, "#%s  %s  %s\n", field(is, "number"), field(is, "title"), field(is, "url"))
				}))
			},
		},
	)
	return ws
}

// workspacePath is the API path of the workspace ref, followed by rest.
func workspacePath(ref, rest string) string { return "/workspaces/" + url.PathEscape(ref) + rest }

// newRegisterWorkspaceCmd returns `outpost workspaces register`. The
// credential is read from --credential-file or standard input, never from
// an argument; only the flags given are sent.
func newRegisterWorkspaceCmd() *cobra.Command {
	var hubKind, repo, hubURL, branch, health, image, credentialFile string
	var healthTimeout int
	var adoptPolicy, acceptWeak bool
	var protect, protectBlock []string
	register := &cobra.Command{
		Use:   "register <name>",
		Short: "Register a workspace; the hub's credential is read from stdin or --credential-file",
		Long: "Register a workspace after its four checks pass. The hub's credential is read from\n" +
			"--credential-file or standard input, without one trailing line break; Parley and GitHub\n" +
			"need one. For a plain Git hub, standard input is read only when it is not a terminal,\n" +
			"and an empty credential registers the repository without one.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body := map[string]any{"name": args[0]}
			flags := cmd.Flags()
			for _, f := range []struct {
				flag, key string
				value     any
			}{
				{"hub", "hub", hubKind},
				{"repo", "repo", repo},
				{"hub-url", "hub_url", hubURL},
				{"default-branch", "default_branch", branch},
				{"health", "health_command", health},
				{"health-timeout", "health_timeout_s", healthTimeout},
				{"image", "image", image},
				{"adopt-policy", "adopt_policy", adoptPolicy},
				{"accept-weak-policy", "accept_weak_policy", acceptWeak},
			} {
				if flags.Changed(f.flag) {
					body[f.key] = f.value
				}
			}
			if len(protect) > 0 || len(protectBlock) > 0 {
				rules, err := protectedRules(protect, protectBlock)
				if err != nil {
					return err
				}
				body["protected"] = rules
			}
			credential, err := readCredential(cmd, hubKind, credentialFile)
			if err != nil {
				return err
			}
			if credential != "" {
				body["credential"] = credential
			}
			timeout := workspaces.DefaultHealthTimeoutS
			if flags.Changed("health-timeout") {
				timeout = healthTimeout
			}
			defer waitForHealth(cmd, timeout)()
			return call(cmd, http.MethodPost, "/workspaces", body, printWorkspace("Registered workspace"))
		},
	}
	f := register.Flags()
	f.StringVar(&hubKind, "hub", "", "hub of the repository: parley, github, gitlab or git")
	f.StringVar(&repo, "repo", "", "the repository: a Parley workspace's slug, owner/name on GitHub, the URL of a plain Git repository")
	f.StringVar(&hubURL, "hub-url", "", "URL of the Parley hub, or GitHub's API base URL (default https://api.github.com)")
	f.StringVar(&branch, "default-branch", "", "the branch work lands on")
	f.StringVar(&health, "health", "", "health command, run with sh -c in the repository on the default branch")
	f.IntVar(&healthTimeout, "health-timeout", workspaces.DefaultHealthTimeoutS, "seconds the health command may run")
	f.StringVar(&image, "image", "", "container image the health command runs in; it must hold git and sh")
	f.BoolVar(&adoptPolicy, "adopt-policy", false, "add Outpost's checks to the Parley hub's landing policy")
	f.BoolVar(&acceptWeak, "accept-weak-policy", false, "register a GitHub repository whose branch protection lacks Outpost's checks, or a GitLab project")
	f.StringArrayVar(&protect, "protect", nil, "protect paths matching GLOB until the member APPROVER approves, as GLOB=APPROVER; repeatable")
	f.StringArrayVar(&protectBlock, "protect-block", nil, "never land changes to paths matching GLOB; repeatable")
	f.StringVar(&credentialFile, "credential-file", "", "read the hub's credential from this file instead of stdin")
	return register
}

// protectedRules builds a registration's protected list: each GLOB=APPROVER
// of protect, then each glob of block.
func protectedRules(protect, block []string) ([]map[string]any, error) {
	var rules []map[string]any
	for _, p := range protect {
		i := strings.LastIndex(p, "=")
		if i <= 0 || i == len(p)-1 {
			return nil, apikit.NewCLIError(2, fmt.Sprintf("--protect wants GLOB=APPROVER, not %q", p))
		}
		rules = append(rules, map[string]any{"glob": p[:i], "approver": p[i+1:]})
	}
	for _, glob := range block {
		rules = append(rules, map[string]any{"glob": glob, "block": true})
	}
	return rules, nil
}

// readCredential reads a hub's credential from the file when one is named,
// else from the command's standard input, and removes one trailing "\n" or
// "\r\n". Parley, GitHub and GitLab need a credential: an empty one is refused
// with exit code 2, before any request. For another hub standard input is
// read only when it is not a terminal, and an empty credential is none.
func readCredential(cmd *cobra.Command, hubKind, file string) (string, error) {
	required := hubKind == "parley" || hubKind == "github" || hubKind == "gitlab"
	var raw []byte
	var err error
	switch {
	case file != "":
		raw, err = os.ReadFile(file)
	case !required && isTerminal(cmd.InOrStdin()):
		return "", nil
	default:
		raw, err = io.ReadAll(cmd.InOrStdin())
	}
	if err != nil {
		return "", apikit.NewCLIError(2, err.Error())
	}
	credential := string(raw)
	if v, ok := strings.CutSuffix(credential, "\r\n"); ok {
		credential = v
	} else {
		credential = strings.TrimSuffix(credential, "\n")
	}
	if credential == "" && required {
		if file != "" {
			return "", apikit.NewCLIError(2, file+": empty file")
		}
		return "", apikit.NewCLIError(2, "no credential on stdin")
	}
	return credential, nil
}

// isTerminal reports whether r is a terminal.
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// waitForHealth gives the command a context whose deadline is the health
// timeout of timeoutS seconds plus healthGrace, so that apikit's client
// does not apply its own, shorter, default. A timeout below one second is
// the default one. The returned function releases the context.
func waitForHealth(cmd *cobra.Command, timeoutS int) context.CancelFunc {
	if timeoutS < 1 {
		timeoutS = workspaces.DefaultHealthTimeoutS
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), time.Duration(timeoutS)*time.Second+healthGrace)
	cmd.SetContext(ctx)
	return cancel
}

// newSetWorkspaceCmd returns `outpost workspaces set`, which sends only the
// settings given.
func newSetWorkspaceCmd() *cobra.Command {
	var models []string
	var health, image, allowedHosts string
	var healthTimeout int
	var paused, resumed bool
	set := &cobra.Command{
		Use:   "set <workspace>",
		Short: "Change a workspace's models, health command, image, allowed hosts, or pause it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body := map[string]any{}
			flags := cmd.Flags()
			if len(models) > 0 {
				byRole := map[string]any{}
				for _, m := range models {
					role, model, ok := strings.Cut(m, "=")
					provider := ""
					if i := strings.LastIndex(model, "@"); i >= 0 {
						model, provider = model[:i], model[i+1:]
						ok = ok && provider != ""
					}
					if !ok || role == "" || model == "" {
						return apikit.NewCLIError(2, fmt.Sprintf("--model wants ROLE=MODEL[@PROVIDER], not %q", m))
					}
					setting := map[string]any{"model": model}
					if provider != "" {
						setting["provider"] = provider
					}
					byRole[role] = setting
				}
				body["models"] = byRole
			}
			if flags.Changed("health") {
				body["health_command"] = health
			}
			if flags.Changed("health-timeout") {
				body["health_timeout_s"] = healthTimeout
			}
			if flags.Changed("image") {
				body["image"] = image
			}
			if flags.Changed("paused") {
				body["paused"] = paused
			}
			if flags.Changed("resumed") {
				body["paused"] = !resumed
			}
			plain := printWorkspace("Changed workspace")
			if flags.Changed("allowed-hosts") {
				// Sent as given, split at commas: the API validates them.
				hosts := []string{}
				for _, h := range strings.Split(allowedHosts, ",") {
					if h = strings.TrimSpace(h); h != "" {
						hosts = append(hosts, h)
					}
				}
				body["allowed_hosts"] = hosts
				if len(body) == 1 {
					plain = func(w io.Writer, v any) {
						var shown []string
						if m, ok := v.(map[string]any); ok {
							list, _ := m["allowed_hosts"].([]any)
							for _, h := range list {
								shown = append(shown, fmt.Sprint(h))
							}
						}
						fmt.Fprintf(w, "workspace %s: allowed hosts %s\n", args[0], strings.Join(shown, ", "))
					}
				}
			}
			return call(cmd, http.MethodPatch, workspacePath(args[0], ""), body, plain)
		},
	}
	f := set.Flags()
	f.StringVar(&allowedHosts, "allowed-hosts", "", "the hosts the workspace's tasks may reach beyond the defaults, comma-separated host names or *.domain; empty for none")
	f.StringArrayVar(&models, "model", nil, "the model of a role (planner, implementer, reviewer), as ROLE=MODEL[@PROVIDER]; repeatable")
	f.StringVar(&health, "health", "", "health command, run with sh -c in the repository on the default branch")
	f.IntVar(&healthTimeout, "health-timeout", workspaces.DefaultHealthTimeoutS, "seconds the health command may run")
	f.StringVar(&image, "image", "", "container image the workspace's containers run")
	f.BoolVar(&paused, "paused", false, "pause the workspace")
	f.BoolVar(&resumed, "resumed", false, "resume a paused workspace")
	set.MarkFlagsMutuallyExclusive("paused", "resumed")
	return set
}

// newRecheckWorkspaceCmd returns `outpost workspaces recheck`.
func newRecheckWorkspaceCmd() *cobra.Command {
	var healthTimeout int
	recheck := &cobra.Command{
		Use:   "recheck <workspace>",
		Short: "Run a workspace's four checks again and set its state from them",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			defer waitForHealth(cmd, healthTimeout)()
			return call(cmd, http.MethodPost, workspacePath(args[0], "/recheck"), nil, printWorkspace("Rechecked workspace"))
		},
	}
	recheck.Flags().IntVar(&healthTimeout, "health-timeout", workspaces.DefaultHealthTimeoutS,
		"the workspace's health timeout in seconds; the command waits this plus 120 seconds for the answer")
	return recheck
}

// newProtectCmd returns `outpost workspaces protect`.
func newProtectCmd() *cobra.Command {
	var approver string
	var block bool
	protect := &cobra.Command{
		Use:   "protect <workspace> <glob>",
		Short: "Protect paths matching a pattern: wait for a member's approval, or never land",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			body := map[string]any{"glob": args[1]}
			if cmd.Flags().Changed("approver") {
				body["approver"] = approver
			}
			if cmd.Flags().Changed("block") {
				body["block"] = block
			}
			return call(cmd, http.MethodPost, workspacePath(args[0], "/protected"), body, func(w io.Writer, v any) {
				fmt.Fprintf(w, "Protected %s in workspace %s: %s\n", field(v, "glob"), args[0], protection(v))
			})
		},
	}
	protect.Flags().StringVar(&approver, "approver", "", "id of the member whose approval changes to these paths wait for")
	protect.Flags().BoolVar(&block, "block", false, "never land changes to these paths")
	protect.MarkFlagsMutuallyExclusive("approver", "block")
	return protect
}

// protection says what a protected path demands.
func protection(p any) string {
	if field(p, "block") == "true" {
		return "never lands"
	}
	if approver := field(p, "approver_id"); approver != "" {
		return "waits for " + approver
	}
	return "waits for Outpost's checks"
}

// printWorkspaceLine prints a workspace on one line: name, id, hub, state
// and whether it accepts work items.
func printWorkspaceLine(w io.Writer, v any) {
	items := "work items allowed"
	if field(v, "items_allowed") != "true" {
		items = "no work items"
	}
	paused := ""
	if field(v, "paused") == "true" {
		paused = "  paused"
	}
	fmt.Fprintf(w, "%s  %s  %s  %s  %s%s\n", field(v, "name"), field(v, "id"), field(v, "hub"), field(v, "state"), items, paused)
}

// printWorkspace returns a printer of a workspace's view under a heading
// that starts with what. A view never holds the credential.
func printWorkspace(what string) func(io.Writer, any) {
	return func(w io.Writer, v any) {
		m, _ := v.(map[string]any)
		fmt.Fprintf(w, "%s %s (%s)\n", what, field(v, "name"), field(v, "id"))
		hubLine := field(v, "hub") + " " + field(v, "repo")
		if u := field(v, "hub_url"); u != "" {
			hubLine += " at " + u
		}
		fmt.Fprintf(w, "  Hub:        %s, branch %s\n", hubLine, field(v, "default_branch"))
		state := field(v, "state")
		if reason := field(v, "state_reason"); reason != "" {
			state += ": " + firstLine(reason)
		}
		fmt.Fprintf(w, "  State:      %s\n", state)
		fmt.Fprintf(w, "  Guarantee:  %s\n", field(v, "guarantee"))
		items := "allowed"
		if field(v, "items_allowed") != "true" {
			items = "not allowed: " + field(v, "items_reason")
		}
		fmt.Fprintf(w, "  Work items: %s\n", items)
		fmt.Fprintf(w, "  Health:     %s (%s s) in %s\n", field(v, "health_command"), field(v, "health_timeout_s"), field(v, "image"))
		if field(v, "paused") == "true" {
			fmt.Fprintln(w, "  Paused")
		}
		models, _ := m["models"].(map[string]any)
		for _, role := range sortedKeys(models) {
			model := field(models[role], "model")
			if p := field(models[role], "provider"); p != "" {
				model += " from " + p
			}
			fmt.Fprintf(w, "  Model:      %s %s\n", role, model)
		}
		paths, _ := m["protected_paths"].([]any)
		for _, p := range paths {
			fmt.Fprintf(w, "  Protected:  %s, %s (%s)\n", field(p, "glob"), protection(p), field(p, "origin"))
		}
		capabilities, _ := m["capabilities"].(map[string]any)
		for _, name := range sortedKeys(capabilities) {
			if field(capabilities[name], "available") != "true" {
				fmt.Fprintf(w, "  Unavailable: %s: %s\n", name, field(capabilities[name], "reason"))
			}
		}
		warnings, _ := m["warnings"].([]any)
		for _, warning := range warnings {
			fmt.Fprintf(w, "  Warning:    %v\n", warning)
		}
	}
}

// firstLine is s up to its first line break.
func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

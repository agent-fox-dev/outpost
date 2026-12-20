package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// The guard's defaults, when neither its environment nor session.env sets
// them.
const (
	guardRetryWindow = 60 * time.Second
	guardRetryEvery  = 5 * time.Second
	guardPollWait    = 60 * time.Second
	// guardClientTimeout bounds one request: longer than the longest poll.
	guardClientTimeout = 75 * time.Second
)

func newGuardCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "guard",
		Short: "Hold an agent's tool call until Outpost allows it (run by the agent's hook)",
		Long: "guard reads the agent's PreToolUse hook input on standard input, asks the task's Outpost server about the " +
			"tool call with the session's token, waits for the verdict, and prints the hook's answer. It runs inside a task's " +
			"container, configured by OUTPOST_SESSION_URL and OUTPOST_TASK or $HOME/.outpost/session.env.",
		Annotations: map[string]string{"auth": "none"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			input, err := io.ReadAll(cmd.InOrStdin())
			if err != nil {
				return err
			}
			allow, reason := newGuardClient().decide(input)
			decision := "deny"
			if allow {
				decision = "allow"
			}
			line, err := json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
				"hookEventName": "PreToolUse", "permissionDecision": decision, "permissionDecisionReason": reason,
			}})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(line))
			return err
		},
	}
	cmd.AddCommand(newGuardPrePushCmd())
	return cmd
}

func newGuardPrePushCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "pre-push <remote> <url>",
		Short: "Check a push with Outpost (run by git's pre-push hook)",
		Long: "pre-push reads the refs git pushes on standard input, asks the task's Outpost server about them as one " +
			"call, and exits 0 only when Outpost allows the push.",
		Annotations: map[string]string{"auth": "none"},
		Args:        cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			lines, err := io.ReadAll(cmd.InOrStdin())
			if err != nil {
				return err
			}
			gc := newGuardClient()
			own := "refs/heads/outpost/" + gc.task
			var refs []map[string]string
			branch := ""
			for _, line := range strings.Split(strings.TrimSpace(string(lines)), "\n") {
				f := strings.Fields(line)
				if len(f) != 4 {
					continue
				}
				refs = append(refs, map[string]string{"local_ref": f[0], "local_sha": f[1], "remote_ref": f[2], "remote_sha": f[3]})
				// The refusal names the first ref that is not the session's
				// branch pushed to origin.
				risky := args[0] != "origin" || f[2] != own || strings.Trim(f[1], "0") == ""
				if branch == "" && risky {
					branch = strings.TrimPrefix(f[2], "refs/heads/")
				}
			}
			if branch == "" && len(refs) > 0 {
				branch = strings.TrimPrefix(refs[0]["remote_ref"], "refs/heads/")
			}
			input, err := json.Marshal(map[string]any{"hook_event_name": "PrePush", "tool_name": "git-pre-push",
				"tool_input": map[string]any{"remote": args[0], "url": args[1], "refs": refs}})
			if err != nil {
				return err
			}
			allow, reason := gc.decide(input)
			if allow {
				return gc.previousPrePush(cmd, args, lines)
			}
			msg := fmt.Sprintf("outpost: push to %s refused", branch)
			fmt.Fprintf(cmd.ErrOrStderr(), "%s\noutpost: %s\n", msg, reason)
			return apikit.NewCLIError(1, msg)
		},
	}
}

// guardClient asks a task's guard routes.
type guardClient struct {
	home, url, task, prevHooks        string
	retryWindow, retryEvery, pollWait time.Duration
	http                              *http.Client
}

// newGuardClient reads the guard's settings from its environment, else
// from $HOME/.outpost/session.env.
func newGuardClient() *guardClient {
	home, _ := os.UserHomeDir()
	if h := os.Getenv("HOME"); h != "" {
		home = h
	}
	file := readEnvFile(filepath.Join(home, ".outpost", "session.env"))
	get := func(k string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return file[k]
	}
	duration := func(k string, def time.Duration) time.Duration {
		if d, err := time.ParseDuration(get(k)); err == nil && d > 0 {
			return d
		}
		return def
	}
	return &guardClient{
		home: home, url: strings.TrimSuffix(get("OUTPOST_SESSION_URL"), "/"), task: get("OUTPOST_TASK"),
		retryWindow: duration("OUTPOST_GUARD_RETRY_WINDOW", guardRetryWindow),
		retryEvery:  duration("OUTPOST_GUARD_RETRY_EVERY", guardRetryEvery),
		pollWait:    duration("OUTPOST_GUARD_POLL_WAIT", guardPollWait),
		prevHooks:   get("OUTPOST_PREV_HOOKS"),
		// The session's proxy variables are for its programs: the guard
		// reaches the server directly, with or without the proxy.
		http: &http.Client{Timeout: guardClientTimeout, Transport: &http.Transport{Proxy: nil}},
	}
}

// previousPrePush runs the repository's previous pre-push hook, when it
// has an executable one, with git's arguments and the ref lines on its
// standard input; the guard's exit status is the hook's.
func (c *guardClient) previousPrePush(cmd *cobra.Command, args []string, lines []byte) error {
	if c.prevHooks == "" {
		return nil
	}
	hook := filepath.Join(c.prevHooks, "pre-push")
	if st, err := os.Stat(hook); err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
		return nil
	}
	run := exec.CommandContext(cmd.Context(), hook, args...)
	run.Stdin = bytes.NewReader(lines)
	run.Stdout, run.Stderr = cmd.OutOrStdout(), cmd.ErrOrStderr()
	err := run.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return &ExitError{Code: exit.ExitCode()}
	}
	return err
}

// ExitError ends the command with the exit code and prints nothing: the
// command it ran printed what there was to say.
type ExitError struct{ Code int }

func (e *ExitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }

// readEnvFile reads the KEY=VALUE lines of a file; none for a file that
// cannot be read.
func readEnvFile(path string) map[string]string {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), "="); ok {
			out[k] = v
		}
	}
	return out
}

// guardVerdict is the guard routes' answer.
type guardVerdict struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	By     string `json:"by"`
	Reason string `json:"reason"`
}

// denial is a request's answer that ends the guard with a deny.
type denial struct{ reason string }

func (d *denial) Error() string { return d.reason }

// decide asks the guard about the hook input and waits for its verdict:
// allow or deny, with the reason.
func (g *guardClient) decide(input []byte) (bool, string) {
	base := g.url + "/api/v1/tasks/" + g.task + "/guard"
	var v guardVerdict
	err := g.request(http.MethodPost, base, input, &v)
	wait := strconv.FormatFloat(g.pollWait.Seconds(), 'f', -1, 64)
	for err == nil && v.State != "allowed" && v.State != "refused" {
		err = g.request(http.MethodGet, base+"/"+v.ID+"?wait="+wait, nil, &v)
	}
	var d *denial
	switch {
	case errors.As(err, &d):
		return false, d.reason
	case err != nil:
		return false, err.Error()
	case v.State == "allowed":
		return true, "allowed by " + v.By
	case v.Reason != "":
		return false, v.Reason
	}
	return false, "refused by " + v.By
}

// request sends one request with the session's token, read again for
// each try, and decodes the answer into v. A server that cannot be
// reached, or answers 5xx, is tried again every retryEvery for
// retryWindow; a 401 is the session's end and another 4xx is denied with
// the API's message.
func (g *guardClient) request(method, url string, body []byte, v any) error {
	deadline := time.Now().Add(g.retryWindow)
	for {
		resp, err := g.send(method, url, body)
		if err == nil && resp.StatusCode < 500 {
			defer resp.Body.Close()
			data, _ := io.ReadAll(resp.Body)
			switch {
			case resp.StatusCode == http.StatusUnauthorized:
				return &denial{"the session ended"}
			case resp.StatusCode >= 400:
				var env struct {
					Error struct {
						Message string `json:"message"`
					} `json:"error"`
				}
				if json.Unmarshal(data, &env) != nil || env.Error.Message == "" {
					return &denial{fmt.Sprintf("Outpost answered %d", resp.StatusCode)}
				}
				return &denial{env.Error.Message}
			}
			if err := json.Unmarshal(data, v); err != nil {
				return &denial{"Outpost could not be reached: " + err.Error()}
			}
			return nil
		}
		if err == nil {
			err = fmt.Errorf("Outpost answered %d", resp.StatusCode)
			resp.Body.Close()
		}
		left := time.Until(deadline)
		if left <= 0 {
			return &denial{"Outpost could not be reached: " + err.Error()}
		}
		time.Sleep(min(g.retryEvery, left))
	}
}

func (g *guardClient) send(method, url string, body []byte) (*http.Response, error) {
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	token, err := os.ReadFile(filepath.Join(g.home, ".outpost", "token"))
	if err != nil {
		return nil, fmt.Errorf("reading the session token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return g.http.Do(req)
}

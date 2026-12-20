package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
	"golang.org/x/term"
)

// newWaitCmds returns the task commands of sleeping and waiting: the idle
// timeout, check-ins, CI waits, services, previews and the terminal.
func newWaitCmds() []*cobra.Command {
	return []*cobra.Command{
		newSetTaskCmd(),
		&cobra.Command{
			Use:   "checkins <n>",
			Short: "List task n's scheduled check-ins",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodGet, taskPath(args[0], "/checkins"), nil, printList("checkins", "No check-ins", printCheckinLine))
			},
		},
		newCheckinCmd(),
		&cobra.Command{
			Use:   "uncheckin <n> <id>",
			Short: "Cancel check-in id of task n",
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodDelete, taskPath(args[0], "/checkins/"+url.PathEscape(args[1])), nil,
					func(w io.Writer, _ any) { fmt.Fprintf(w, "cancelled %s\n", args[1]) })
			},
		},
		&cobra.Command{
			Use:   "wait-ci <n> <ref>",
			Short: "Wait for the CI of ref's head on the workspace's hub; task n's agent gets the result",
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodPost, taskPath(args[0], "/ci-waits"), map[string]any{"ref": args[1]},
					func(w io.Writer, v any) {
						sha := field(v, "sha")
						if len(sha) > 7 {
							sha = sha[:7]
						}
						fmt.Fprintf(w, "%s waiting for %s at %s\n", field(v, "id"), field(v, "ref"), sha)
					})
			},
		},
		&cobra.Command{
			Use:   "services <n>",
			Short: "List the services of task n's .agents/services.yaml",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return call(cmd, http.MethodGet, taskPath(args[0], "/services"), nil, printList("services", "No services", printServiceLine))
			},
		},
		&cobra.Command{
			Use:   "preview <n> <port>",
			Short: "Open a preview of the service on port of task n; prints its URL, valid 8 hours",
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				port, err := strconv.Atoi(args[1])
				if err != nil {
					return fmt.Errorf("port %q is not a number", args[1])
				}
				client, err := apikit.CLIClientFromCmd(cmd)
				if err != nil {
					return apikit.CLIHandleError(cmd, err)
				}
				return call(cmd, http.MethodPost, taskPath(args[0], "/previews"), map[string]any{"port": port},
					func(w io.Writer, v any) {
						fmt.Fprintln(w, strings.TrimRight(client.EndpointURL(), "/")+field(v, "url"))
					})
			},
		},
		newTerminalCmd(),
	}
}

// newSetTaskCmd returns `outpost tasks set <n>`, which sends only the
// flags given, as given: the API validates them.
func newSetTaskCmd() *cobra.Command {
	var idle int
	var mode string
	cmd := &cobra.Command{
		Use:   "set <n>",
		Short: "Change task n's settings: its idle timeout, its permission mode",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			flags := cmd.Flags()
			body := map[string]any{}
			if flags.Changed("idle-timeout") {
				body["idle_timeout_m"] = idle
			}
			if flags.Changed("mode") {
				body["mode"] = mode
			}
			if len(body) == 0 {
				return errors.New("give --idle-timeout or --mode")
			}
			return call(cmd, http.MethodPatch, taskPath(args[0], ""), body, func(w io.Writer, v any) {
				if flags.Changed("idle-timeout") {
					fmt.Fprintf(w, "idle timeout %s minutes\n", field(v, "idle_timeout_m"))
				}
				if flags.Changed("mode") {
					fmt.Fprintf(w, "task %s: mode %s\n", field(v, "number"), field(v, "mode"))
				}
			})
		},
	}
	cmd.Flags().IntVar(&idle, "idle-timeout", 0, "minutes idle after its last turn before the task may sleep: 5, 10, 15 or 30")
	cmd.Flags().StringVar(&mode, "mode", "", "the permission mode: auto, where a reviewer and the owner check risky actions, or full; it applies from the next turn")
	return cmd
}

// newCheckinCmd returns `outpost tasks checkin <n>`, which sends only the
// flags given.
func newCheckinCmd() *cobra.Command {
	var at, until, note string
	var in, every int
	cmd := &cobra.Command{
		Use:   "checkin <n>",
		Short: "Schedule a check-in of task n: a message to its agent --in minutes or --at a time, repeating --every minutes",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body := map[string]any{"note": note}
			flags := cmd.Flags()
			if flags.Changed("in") {
				body["in_minutes"] = in
			}
			if flags.Changed("at") {
				body["at"] = at
			}
			if flags.Changed("every") {
				body["every_minutes"] = every
			}
			if flags.Changed("until") {
				body["until"] = until
			}
			return call(cmd, http.MethodPost, taskPath(args[0], "/checkins"), body,
				func(w io.Writer, v any) { fmt.Fprintf(w, "%s %s\n", field(v, "id"), field(v, "next_at")) })
		},
	}
	cmd.Flags().IntVar(&in, "in", 0, "minutes from now")
	cmd.Flags().StringVar(&at, "at", "", "the time, RFC 3339")
	cmd.Flags().IntVar(&every, "every", 0, "repeat every this many minutes, at least 5")
	cmd.Flags().StringVar(&until, "until", "", "repeat until this time, RFC 3339 (default 7 days from now)")
	cmd.Flags().StringVar(&note, "note", "", "the note the agent receives")
	return cmd
}

// printCheckinLine prints "<id> <next_at> <every Nm|once> <note>".
func printCheckinLine(w io.Writer, v any) {
	every := "once"
	if e := field(v, "every_minutes"); e != "" {
		every = "every " + e + "m"
	}
	fmt.Fprintf(w, "%s %s %s %s\n", field(v, "id"), field(v, "next_at"), every, field(v, "note"))
}

// printServiceLine prints "<name> <port or -> running|stopped".
func printServiceLine(w io.Writer, v any) {
	port := field(v, "port")
	if port == "" {
		port = "-"
	}
	state := "stopped"
	if m, _ := v.(map[string]any); m["running"] == true {
		state = "running"
	}
	fmt.Fprintf(w, "%s %s %s\n", field(v, "name"), port, state)
}

// newTerminalCmd returns `outpost tasks terminal <n>`: it opens the
// task's terminal and connects the local terminal to it, in raw mode,
// until the shell exits.
func newTerminalCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "terminal <n>",
		Short: "Open a shell in task n's container, connected to this terminal until it exits",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			in, ok := cmd.InOrStdin().(*os.File)
			if !ok || !term.IsTerminal(int(in.Fd())) {
				return errors.New("outpost tasks terminal needs a terminal on standard input")
			}
			client, err := apikit.CLIClientFromCmd(cmd)
			if err != nil {
				return apikit.CLIHandleError(cmd, err)
			}
			answer, err := client.DoRequest(cmd.Context(), http.MethodPost, taskPath(args[0], "/terminal"), nil)
			if err != nil {
				return apikit.CLIHandleError(cmd, err)
			}
			path := field(answer, "url")
			base := strings.TrimRight(client.EndpointURL(), "/")
			socket := "ws" + strings.TrimPrefix(base, "http") + path
			err = runTerminal(cmd.Context(), socket, in, cmd.OutOrStdout())
			var refused *apikit.APIError
			if errors.As(err, &refused) {
				return apikit.CLIHandleError(cmd, err)
			}
			return err
		},
	}
}

// socketRefused is the API's error of a terminal socket the server
// answered with an error status: its envelope's code and message, else
// the status.
func socketRefused(resp *http.Response) *apikit.APIError {
	var envelope struct {
		Error apikit.APIError `json:"error"`
	}
	if resp.Body != nil && json.NewDecoder(resp.Body).Decode(&envelope) == nil &&
		envelope.Error.Code != 0 && envelope.Error.Message != "" {
		return &envelope.Error
	}
	return &apikit.APIError{Code: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
}

// runTerminal dials the terminal's WebSocket and relays the local
// terminal, in raw mode, to it: its size first and on every SIGWINCH,
// then its input as binary frames, writing the output to out. It ends
// when the shell does, the local terminal restored.
func runTerminal(ctx context.Context, socket string, in *os.File, out io.Writer) error {
	conn, resp, err := websocket.Dial(ctx, socket, nil)
	if err != nil {
		if resp != nil && resp.StatusCode >= 400 {
			return socketRefused(resp)
		}
		return fmt.Errorf("opening the terminal: %w", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	fd := int(in.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return fmt.Errorf("putting the terminal in raw mode: %w", err)
	}
	defer func() { _ = term.Restore(fd, state) }()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sendSize := func() {
		cols, rows, err := term.GetSize(fd)
		if err != nil {
			return
		}
		frame, _ := json.Marshal(map[string]any{"resize": map[string]int{"cols": cols, "rows": rows}})
		_ = conn.Write(ctx, websocket.MessageText, frame)
	}
	sendSize()
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-winch:
				sendSize()
			}
		}
	}()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				if werr := conn.Write(ctx, websocket.MessageBinary, buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			status := websocket.CloseStatus(err)
			if status == websocket.StatusNormalClosure || status == websocket.StatusGoingAway {
				return nil
			}
			return fmt.Errorf("the terminal ended: %w", err)
		}
		if typ == websocket.MessageBinary {
			if _, err := out.Write(data); err != nil {
				return err
			}
		}
	}
}

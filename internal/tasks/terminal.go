package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/sessions"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// TerminalTTL is how long a terminal ticket may be used, once.
const TerminalTTL = 5 * time.Minute

// TerminalWait is the default of Options.TerminalWait: how long a
// terminal waits for its task's container to run before 502.
const TerminalWait = 60 * time.Second

// MsgTerminalNotFound answers a WebSocket under /t/ whose ticket is
// unknown, used, expired, of an archived task, of a user who may no
// longer open the task, or not a terminal ticket.
const MsgTerminalNotFound = "terminal not found"

// TerminalShell is the command line of a terminal: the user's login shell.
var TerminalShell = []string{"sh", "-lc", "exec ${SHELL:-sh} -l"}

// openTerminal serves POST /tasks/:n/terminal for the task's owner: a
// terminal ticket valid TerminalTTL, answered as {url: "/t/<ticket>",
// expires_at}; an asleep task is woken ("the terminal") before the answer,
// which does not wait for it.
func (h *Handlers) openTerminal(c echo.Context) error {
	if _, session := sessions.TaskOf(c); session {
		return echo.NewHTTPError(http.StatusForbidden, MsgSessionTicket)
	}
	t, err := h.at(c, RoleDriver)
	if err != nil {
		return err
	}
	if t.archivedAt.Valid {
		return echo.NewHTTPError(http.StatusConflict, MsgArchived)
	}
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	tk, expires, err := h.Runner.mintTicket(ctx, TicketTerminal, t.number, me, 0, TerminalTTL)
	if err != nil {
		return err
	}
	if t.state == StateAsleep {
		if err := h.Runner.Wake(ctx, t.number, "the terminal"); err != nil {
			return err
		}
	}
	return c.JSON(http.StatusCreated, map[string]any{"url": "/t/" + tk, "expires_at": format(expires)})
}

// RegisterTerminals mounts /t/<ticket>, outside the API and without a
// credential: the ticket is the credential.
func (h *Handlers) RegisterTerminals(e *echo.Echo) {
	e.GET("/t/:ticket", h.serveTerminal)
}

// serveTerminal serves the WebSocket of a terminal ticket, used once: a
// login shell as the agent's user in the repository on a terminal, with
// the session's secrets, TERM=xterm-256color and HOME. Binary frames
// carry input and output; a text frame {"resize": {"cols", "rows"}} sets
// the terminal's size. The connection holds the task awake; its close
// ends the shell, and the shell's end closes it.
func (h *Handlers) serveTerminal(c echo.Context) error {
	ctx := c.Request().Context()
	raw := c.Param("ticket")
	tk, err := h.Runner.findTicket(ctx, raw, TicketTerminal)
	if errors.Is(err, errNoTicket) {
		return apikit.WriteAPIError(c, http.StatusNotFound, MsgTerminalNotFound)
	}
	if err != nil {
		return err
	}
	t, err := loadTask(ctx, h.DB.SqlDB, tk.task)
	if errors.Is(err, errNoTask) {
		return apikit.WriteAPIError(c, http.StatusNotFound, MsgTerminalNotFound)
	}
	if err != nil {
		return err
	}
	member, err := team.IsMember(ctx, h.DB.SqlDB, h.TeamID, tk.userID)
	if err != nil {
		return err
	}
	// The ticket holds while its member may open the task's terminal.
	role, err := Role(ctx, h.DB.SqlDB, t.number, tk.userID)
	if err != nil {
		return err
	}
	if tk.used || t.archivedAt.Valid || role < RoleDriver || !member {
		return apikit.WriteAPIError(c, http.StatusNotFound, MsgTerminalNotFound)
	}
	used, err := h.Runner.useTicket(ctx, tk.hash)
	if err != nil {
		return err
	}
	if !used {
		return apikit.WriteAPIError(c, http.StatusNotFound, MsgTerminalNotFound)
	}

	// The hold comes first, then the wake: a task the sleep check is
	// putting to sleep meanwhile is asleep once Wake has its lock.
	release := h.Runner.Hold(t.number)
	defer release()
	if err := h.Runner.Wake(ctx, t.number, "the terminal"); err != nil {
		return apikit.WriteAPIError(c, http.StatusBadGateway, "terminal unavailable: "+err.Error())
	}
	id, given, err := h.Runner.awaitContainer(ctx, t.number, h.Runner.opts.TerminalWait)
	if err != nil {
		return apikit.WriteAPIError(c, http.StatusBadGateway, "terminal unavailable: "+err.Error())
	}
	env := baseEnv(given)
	env["TERM"] = "xterm-256color"
	proc, err := h.Runner.engine().Exec(context.WithoutCancel(ctx), id, engine.ExecSpec{
		Cmd: TerminalShell, Env: env, Workdir: agent.Workdir, User: agent.User, TTY: true,
	})
	if err != nil {
		return apikit.WriteAPIError(c, http.StatusBadGateway, "terminal unavailable: "+err.Error())
	}
	defer func() {
		_ = proc.Kill()
		_, _ = proc.Wait()
	}()

	conn, err := websocket.Accept(c.Response(), c.Request(), nil)
	if err != nil {
		// Accept answered the request itself.
		return nil
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	relay(context.WithoutCancel(ctx), conn, proc)
	return nil
}

// relay copies the terminal's output to binary frames and binary frames
// to its input, and applies resize frames, until either side ends.
func relay(ctx context.Context, conn *websocket.Conn, proc engine.Proc) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		defer cancel()
		buf := make([]byte, 32<<10)
		out := proc.Stdout()
		for {
			n, err := out.Read(buf)
			if n > 0 {
				if werr := conn.Write(ctx, websocket.MessageBinary, buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				_ = conn.Close(websocket.StatusNormalClosure, "the shell ended")
				return
			}
		}
	}()
	in := proc.Stdin()
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		switch typ {
		case websocket.MessageBinary:
			if _, err := in.Write(data); err != nil {
				return
			}
		case websocket.MessageText:
			var frame struct {
				Resize *struct {
					Cols int `json:"cols"`
					Rows int `json:"rows"`
				} `json:"resize"`
			}
			if json.Unmarshal(data, &frame) == nil && frame.Resize != nil && frame.Resize.Cols > 0 && frame.Resize.Rows > 0 {
				_ = proc.Resize(frame.Resize.Cols, frame.Resize.Rows)
			}
		}
	}
}

// useTicket marks the ticket used; used is false when it was already.
func (r *Runner) useTicket(ctx context.Context, hash string) (used bool, err error) {
	err = r.write(func() error {
		res, err := r.db.ExecContext(ctx, `UPDATE outpost_tickets SET used_at = ? WHERE ticket_hash = ? AND used_at IS NULL`, r.stamp(), hash)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		used = n == 1
		return err
	})
	return used, err
}

// awaitContainer waits, up to wait, until task n is awake in a running
// container, and answers the container's id and the secrets its session
// was given; after wait, why it is not.
func (r *Runner) awaitContainer(ctx context.Context, n int64, wait time.Duration) (string, map[string]string, error) {
	deadline := time.Now().Add(wait)
	for {
		t, err := loadTask(ctx, r.db, n)
		if err != nil {
			return "", nil, err
		}
		if t.containerID != "" && (t.state == StateIdle || t.state == StateWorking) {
			given, err := r.sessionSecrets(ctx, t)
			return t.containerID, given, err
		}
		if !time.Now().Before(deadline) {
			return "", nil, fmt.Errorf("task %d is %s after %v", n, t.state, wait)
		}
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

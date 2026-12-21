package items

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/team"
	"github.com/txsvc/apikit"
)

// agentAuthor heads the agent's texts in a promoted task's conversation.
const agentAuthor = "agent"

// registerPromote mounts POST /tasks/:n/promote on the API group, under
// the scopes tasks:read and items:write.
func (h *Handlers) registerPromote(api *echo.Group) {
	api.POST("/tasks/:n/promote", h.write(taskScope("read", h.promote)), team.RequireMember(h.DB.SqlDB, h.TeamID))
}

// taskScope requires the tasks scope action of the caller's token.
func taskScope(action string, next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if err := apikit.RequirePermission(c, "tasks", action); err != nil {
			return echo.NewHTTPError(http.StatusForbidden, msgLacksScope("tasks:"+action))
		}
		return next(c)
	}
}

// promote serves POST /tasks/:n/promote: the task's owner makes an item
// of it on its workspace, owned by them, whose text is the task's
// conversation. A member without a role on the task is answered 404, a
// Driver or Watcher 403.
func (h *Handlers) promote(c echo.Context) error {
	me, err := h.callerOf(c)
	if err != nil {
		return err
	}
	if me.ID == "" {
		return echo.NewHTTPError(http.StatusForbidden, team.MsgAdminTokenNotPerson)
	}
	n, err := strconv.ParseInt(c.Param("n"), 10, 64)
	if err != nil || n < 1 {
		return echo.NewHTTPError(http.StatusNotFound, tasks.MsgTaskNotFound)
	}
	ctx := c.Request().Context()
	role, err := tasks.Role(ctx, h.DB.SqlDB, n, me.ID)
	switch {
	case err != nil:
		return err
	case role == tasks.RoleNone:
		return echo.NewHTTPError(http.StatusNotFound, tasks.MsgTaskNotFound)
	case role != tasks.RoleOwner:
		return echo.NewHTTPError(http.StatusForbidden, tasks.MsgOnlyOwner)
	}
	f, err := fields(c)
	if err != nil {
		return err
	}
	ni := newItem{state: StateNew, sourceTask: n}
	kind, _, ok := text(f, "kind")
	if !ok || !validKind(kind) {
		return bad(MsgBadKind)
	}
	ni.kind = kind
	title, _, ok := text(f, "title")
	if !ok || !validTitle(title) {
		return bad(MsgBadTitle)
	}
	ni.title = title
	if ni.plan, err = flag(f, "plan", true); err != nil {
		return err
	}
	if ni.planApproval, err = flag(f, "plan_approval", true); err != nil {
		return err
	}
	var taskID, workspaceID string
	if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT id, workspace_id FROM outpost_tasks WHERE number = ?`, n).
		Scan(&taskID, &workspaceID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return echo.NewHTTPError(http.StatusNotFound, tasks.MsgTaskNotFound)
		}
		return err
	}
	if ni.workspace, err = workspaceFor(ctx, h.DB.SqlDB, workspaceID); err != nil {
		return err
	}
	if ni.text, err = conversation(ctx, h.DB.SqlDB, taskID); err != nil {
		return err
	}
	if ni.text == "" {
		ni.text = "Promoted from task " + strconv.FormatInt(n, 10) + ", which holds no conversation."
	}
	var number int64
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		var err error
		number, err = insert(ctx, tx, ni, me.ID, "promoted from task "+strconv.FormatInt(n, 10)+" by "+me.Username)
		return err
	})
	if err != nil {
		return err
	}
	h.Wake()
	return h.answerItem(c, http.StatusCreated, number)
}

// conversation is the task's user and agent texts in order, each under
// its author: the sender's username, or agent; cut to MaxText characters.
func conversation(ctx context.Context, db *sql.DB, taskID string) (string, error) {
	rows, err := db.QueryContext(ctx, `SELECT kind, COALESCE(author, ''), data FROM outpost_transcript
		WHERE task_id = ? AND kind IN (?, ?) ORDER BY seq`, taskID, agent.KindUser, agent.KindAgent)
	if err != nil {
		return "", err
	}
	type entry struct{ kind, author, text string }
	var entries []entry
	for rows.Next() {
		var e entry
		var data string
		if err := rows.Scan(&e.kind, &e.author, &data); err != nil {
			rows.Close()
			return "", err
		}
		var v struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(data), &v) != nil || strings.TrimSpace(v.Text) == "" {
			continue
		}
		e.text = v.Text
		entries = append(entries, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		author := agentAuthor
		if e.kind == agent.KindUser {
			author = usernameOf(ctx, db, e.author)
		}
		parts = append(parts, "## "+author+"\n"+e.text)
	}
	return cut(strings.Join(parts, "\n\n"), MaxText), nil
}

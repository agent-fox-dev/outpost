package tasks

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/sessions"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// MemberRole is a member's standing on a task, ordered: none, watcher,
// driver, owner. (Role names the function that answers it.)
type MemberRole int

// The roles, in order.
const (
	RoleNone MemberRole = iota
	RoleWatcher
	RoleDriver
	RoleOwner
)

// String is the role's name.
func (r MemberRole) String() string {
	switch r {
	case RoleWatcher:
		return "watcher"
	case RoleDriver:
		return "driver"
	case RoleOwner:
		return "owner"
	}
	return "none"
}

// The general access of a task.
const (
	GeneralPrivate   = "private"
	GeneralTeamWatch = "team_watch"
	GeneralTeamDrive = "team_drive"
)

// The refusals of the access checks.
const (
	MsgOnlyOwner  = "only the owner can change this"
	MsgOnlyDriver = "only a driver can do this"
	MsgNoSession  = "a session cannot do this"
	MsgBadGeneral = "general must be private, team_watch or team_drive"
	MsgBadGrant   = "role must be watcher or driver"
)

// generalRoles is the role each general access gives every member.
var generalRoles = map[string]MemberRole{GeneralPrivate: RoleNone, GeneralTeamWatch: RoleWatcher, GeneralTeamDrive: RoleDriver}

// grantRoles is the role each grant gives its member.
var grantRoles = map[string]MemberRole{"watcher": RoleWatcher, "driver": RoleDriver}

// Role is the member's role on task n: owner for its owner, else the
// higher of their grant and the task's general access, else none (also
// for a task that does not exist).
func Role(ctx context.Context, q Querier, n int64, userID string) (MemberRole, error) {
	var owner string
	var general, grant sql.NullString
	err := q.QueryRowContext(ctx, `SELECT t.owner_id,
		(SELECT general FROM outpost_task_access WHERE task_number = t.number),
		(SELECT role FROM outpost_task_grants WHERE task_number = t.number AND user_id = ?)
		FROM outpost_tasks t WHERE t.number = ?`, userID, n).Scan(&owner, &general, &grant)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return RoleNone, nil
	case err != nil:
		return RoleNone, err
	case userID != "" && owner == userID:
		return RoleOwner, nil
	}
	return max(generalRoles[general.String], grantRoles[grant.String]), nil
}

// taskAt reads the task :n names when the caller's role on it is at least
// level, and answers the role. With no role it answers 404 MsgTaskNotFound;
// below level 403, MsgOnlyOwner on an owner's route and MsgOnlyDriver on a
// driver's.
func (h *Handlers) taskAt(c echo.Context, level MemberRole) (*task, MemberRole, error) {
	me, err := team.CallerID(c)
	if err != nil {
		return nil, RoleNone, err
	}
	notFound := echo.NewHTTPError(http.StatusNotFound, MsgTaskNotFound)
	n, err := strconv.ParseInt(c.Param("n"), 10, 64)
	if err != nil {
		return nil, RoleNone, notFound
	}
	ctx := c.Request().Context()
	t, err := loadTask(ctx, h.DB.SqlDB, n)
	if errors.Is(err, errNoTask) {
		return nil, RoleNone, notFound
	}
	if err != nil {
		return nil, RoleNone, err
	}
	role, err := Role(ctx, h.DB.SqlDB, n, me)
	switch {
	case err != nil:
		return nil, RoleNone, err
	case role == RoleNone:
		return nil, RoleNone, notFound
	case role < level && level == RoleOwner:
		return nil, role, echo.NewHTTPError(http.StatusForbidden, MsgOnlyOwner)
	case role < level:
		return nil, role, echo.NewHTTPError(http.StatusForbidden, MsgOnlyDriver)
	}
	return t, role, nil
}

// AnswersFor reports whether the member may answer, for its addressee, a
// request or decision of task n addressed to addresseeID: the addressee is
// the task's owner and the member drives the task.
func AnswersFor(ctx context.Context, q Querier, n int64, addresseeID, userID string) (bool, error) {
	if n == 0 || userID == "" {
		return false, nil
	}
	var owner string
	err := q.QueryRowContext(ctx, `SELECT owner_id FROM outpost_tasks WHERE number = ?`, n).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != addresseeID) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	role, err := Role(ctx, q, n, userID)
	return role >= RoleDriver, err
}

// The audit actions of a task's access and of who holds it.
const (
	ActionAccess   = "task.access"
	ActionGrant    = "task.grant"
	ActionUngrant  = "task.ungrant"
	ActionTakeover = "task.takeover"
	ActionResume   = "task.resume"
)

// recordOn records the actor's action on task n with the details in tx.
func recordOn(ctx context.Context, tx *sql.Tx, n int64, actor audit.Actor, action string, details map[string]any) error {
	if details == nil {
		details = map[string]any{}
	}
	return audit.Record(ctx, tx, audit.Entry{
		At: clock.From(ctx)(), Actor: actor, Action: action, SubjectKind: "task", SubjectID: strconv.FormatInt(n, 10),
		Details: details,
	})
}

// Grant gives the member the role (watcher or driver) on task n in tx,
// replacing a grant they hold, and records task.grant by the actor.
func Grant(ctx context.Context, tx *sql.Tx, n int64, userID, role string, actor audit.Actor) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_task_grants (task_number, user_id, role) VALUES (?, ?, ?)
		ON CONFLICT (task_number, user_id) DO UPDATE SET role = excluded.role`, n, userID, role); err != nil {
		return err
	}
	return recordOn(ctx, tx, n, actor, ActionGrant, map[string]any{"user": userID, "role": role})
}

// Ungrant takes the member's grant on task n away in tx, and records
// task.ungrant by the actor.
func Ungrant(ctx context.Context, tx *sql.Tx, n int64, userID string, actor audit.Actor) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM outpost_task_grants WHERE task_number = ? AND user_id = ?`, n, userID); err != nil {
		return err
	}
	return recordOn(ctx, tx, n, actor, ActionUngrant, map[string]any{"user": userID})
}

// noSession refuses a session token: the agent does not change who may
// reach its task, nor drive it as a person.
func noSession(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if _, session := sessions.TaskOf(c); session {
			return echo.NewHTTPError(http.StatusForbidden, MsgNoSession)
		}
		return next(c)
	}
}

// AccessView is a task's access as the API answers it.
type AccessView struct {
	General string      `json:"general"`
	Grants  []GrantView `json:"grants"`
}

// GrantView is one member's grant on a task.
type GrantView struct {
	User UserRef `json:"user"`
	Role string  `json:"role"`
}

// UserRef names a member.
type UserRef struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

// accessOf reads task n's access.
func accessOf(ctx context.Context, q Querier, n int64) (AccessView, error) {
	v := AccessView{General: GeneralPrivate, Grants: []GrantView{}}
	err := q.QueryRowContext(ctx, `SELECT general FROM outpost_task_access WHERE task_number = ?`, n).Scan(&v.General)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return v, err
	}
	rows, err := q.QueryContext(ctx, `SELECT g.user_id, COALESCE(u.username, ''), g.role FROM outpost_task_grants g
		LEFT JOIN users u ON u.id = g.user_id WHERE g.task_number = ? ORDER BY u.username, g.user_id`, n)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	for rows.Next() {
		var g GrantView
		if err := rows.Scan(&g.User.ID, &g.User.Username, &g.Role); err != nil {
			return v, err
		}
		v.Grants = append(v.Grants, g)
	}
	return v, rows.Err()
}

// getAccess serves GET /tasks/:n/access.
func (h *Handlers) getAccess(c echo.Context) error {
	t, _, err := h.taskAt(c, RoleWatcher)
	if err != nil {
		return err
	}
	v, err := accessOf(c.Request().Context(), h.DB.SqlDB, t.number)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, v)
}

// putAccess serves PUT /tasks/:n/access {general}: the owner sets who in
// the team may watch or drive the task.
func (h *Handlers) putAccess(c echo.Context) error {
	t, _, err := h.taskAt(c, RoleOwner)
	if err != nil {
		return err
	}
	fields, err := team.ReadObject(c)
	if err != nil {
		return err
	}
	general, _, ok := text(fields, "general")
	if _, known := generalRoles[general]; !ok || !known {
		return bad(MsgBadGeneral)
	}
	return h.changeAccess(c, t, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_task_access (task_number, general) VALUES (?, ?)
			ON CONFLICT (task_number) DO UPDATE SET general = excluded.general`, t.number, general); err != nil {
			return err
		}
		return recordOn(ctx, tx, t.number, audit.ActorFrom(c), ActionAccess, map[string]any{"general": general})
	}, http.StatusOK)
}

// putGrant serves PUT /tasks/:n/grants/:user {role}: the owner grants a
// member, named by id or username, watch or drive access.
func (h *Handlers) putGrant(c echo.Context) error {
	t, _, err := h.taskAt(c, RoleOwner)
	if err != nil {
		return err
	}
	fields, err := team.ReadObject(c)
	if err != nil {
		return err
	}
	role, _, ok := text(fields, "role")
	if _, known := grantRoles[role]; !ok || !known {
		return bad(MsgBadGrant)
	}
	user, err := h.member(c, c.Param("user"))
	if err != nil {
		return err
	}
	return h.changeAccess(c, t, func(ctx context.Context, tx *sql.Tx) error {
		return Grant(ctx, tx, t.number, user.ID, role, audit.ActorFrom(c))
	}, http.StatusOK)
}

// deleteGrant serves DELETE /tasks/:n/grants/:user.
func (h *Handlers) deleteGrant(c echo.Context) error {
	t, _, err := h.taskAt(c, RoleOwner)
	if err != nil {
		return err
	}
	user, err := h.member(c, c.Param("user"))
	if err != nil {
		return err
	}
	return h.changeAccess(c, t, func(ctx context.Context, tx *sql.Tx) error {
		return Ungrant(ctx, tx, t.number, user.ID, audit.ActorFrom(c))
	}, http.StatusNoContent)
}

// changeAccess makes the change and answers status, with the access view
// for 200.
func (h *Handlers) changeAccess(c echo.Context, t *task, change func(context.Context, *sql.Tx) error, status int) error {
	ctx := c.Request().Context()
	var v AccessView
	err := h.Runner.write(func() error {
		return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
			if err := change(ctx, tx); err != nil {
				return err
			}
			// A member who lost drive access drives no more: their queued
			// messages are cancelled; a running turn finishes.
			if err := cancelLostDrivers(ctx, tx, t.number); err != nil {
				return err
			}
			var err error
			v, err = accessOf(ctx, tx, t.number)
			return err
		})
	})
	if err != nil {
		return err
	}
	if status == http.StatusNoContent {
		return c.NoContent(status)
	}
	return c.JSON(status, v)
}

// GrantWatch grants the member watcher on task n in tx through Grant,
// unless they already hold a grant there.
func GrantWatch(ctx context.Context, tx *sql.Tx, n int64, userID string, actor audit.Actor) error {
	var held bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM outpost_task_grants WHERE task_number = ? AND user_id = ?)`,
		n, userID).Scan(&held); err != nil || held {
		return err
	}
	return Grant(ctx, tx, n, userID, RoleWatcher.String(), actor)
}

// member resolves ref, a member's id or username, to the member; anyone
// else answers 404 team.MsgMemberNotFound.
func (h *Handlers) member(c echo.Context, ref string) (UserRef, error) {
	var u UserRef
	err := h.DB.SqlDB.QueryRowContext(c.Request().Context(), `SELECT u.id, u.username FROM users u
		JOIN org_members m ON m.user_id = u.id AND m.org_id = ?
		WHERE u.id = ? OR u.username = ? ORDER BY u.id = ? DESC LIMIT 1`, h.TeamID, ref, ref, ref).Scan(&u.ID, &u.Username)
	if errors.Is(err, sql.ErrNoRows) {
		return u, echo.NewHTTPError(http.StatusNotFound, team.MsgMemberNotFound)
	}
	return u, err
}

// sharedTasks are the tasks on which the member has a role but is not the
// owner, newest first, with the role.
func sharedTasks(ctx context.Context, db *sql.DB, me string) ([]*task, []MemberRole, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+taskColumns+taskFrom+` WHERE t.owner_id <> ? AND (
		EXISTS (SELECT 1 FROM outpost_task_access a WHERE a.task_number = t.number AND a.general <> ?)
		OR EXISTS (SELECT 1 FROM outpost_task_grants g WHERE g.task_number = t.number AND g.user_id = ?))
		ORDER BY t.number DESC`, me, GeneralPrivate, me)
	if err != nil {
		return nil, nil, err
	}
	var all []*task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return nil, nil, err
		}
		all = append(all, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var out []*task
	var roles []MemberRole
	for _, t := range all {
		role, err := Role(ctx, db, t.number, me)
		if err != nil {
			return nil, nil, err
		}
		if role != RoleNone {
			out, roles = append(out, t), append(roles, role)
		}
	}
	return out, roles, nil
}

func init() {
	// A task's events reach every member with a role on it; the request's
	// context carries the server's runner, and so its database.
	events.SetTaskAccess(func(ctx context.Context, userID string, n int64) bool {
		r := runnerOf(ctx)
		if r == nil {
			return false
		}
		role, err := Role(ctx, r.db, n, userID)
		return err == nil && role != RoleNone
	})
}

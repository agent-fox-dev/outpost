package brief

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// MsgBadDays refuses a stats window that is not 1 to 90 days.
const MsgBadDays = "days must be 1 to 90"

// Stats are the team's numbers over [From, To].
type Stats struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Days  int    `json:"days"`
	Tasks struct {
		Created  int `json:"created"`
		Finished int `json:"finished"`
	} `json:"tasks"`
	Items struct {
		Created   int `json:"created"`
		Done      int `json:"done"`
		Abandoned int `json:"abandoned"`
		Reverted  int `json:"reverted"`
	} `json:"items"`
	Landings int          `json:"landings"`
	Tokens   Tokens       `json:"tokens"`
	ByMember []MemberUsed `json:"by_member"`
}

// Tokens are input and output tokens.
type Tokens struct {
	Input  int64 `json:"input"`
	Output int64 `json:"output"`
}

// MemberUsed is a member's tokens: those of the turns run on their
// accounts and of their items' sessions.
type MemberUsed struct {
	User struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	} `json:"user"`
	Tokens Tokens `json:"tokens"`
}

// stats serves GET /stats?workspace=&days=: days 1 to 90, 7 by default,
// then the workspace by name.
func (h *Handlers) stats(c echo.Context) error {
	days := 7
	if v := c.QueryParam("days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 90 {
			return echo.NewHTTPError(http.StatusBadRequest, MsgBadDays)
		}
		days = n
	}
	ctx := c.Request().Context()
	ws := ""
	if name := c.QueryParam("workspace"); name != "" {
		err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT id FROM outpost_workspaces WHERE name = ?`, name).Scan(&ws)
		if errors.Is(err, sql.ErrNoRows) {
			return echo.NewHTTPError(http.StatusNotFound, workspaces.MsgNotFound)
		}
		if err != nil {
			return err
		}
	}
	s, err := Count(ctx, h.DB.SqlDB, ws, days, h.now())
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, s)
}

// Count is the team's numbers over the days before now, on the workspace
// ws or, when "", on every workspace.
func Count(ctx context.Context, db *sql.DB, ws string, days int, now time.Time) (Stats, error) {
	from, to := stamp(now.Add(-time.Duration(days)*24*time.Hour)), stamp(now)
	s := Stats{From: from, To: to, Days: days, ByMember: []MemberUsed{}}
	// on limits the rows of the alias's workspace column to ws.
	on := func(col string) string { return " AND (? = '' OR " + col + " = ?)" }
	counts := []struct {
		into  *int
		query string
		args  []any
	}{
		{&s.Tasks.Created, `SELECT COUNT(*) FROM outpost_tasks x WHERE x.created_at >= ? AND x.created_at <= ?` + on("x.workspace_id"), nil},
		{&s.Tasks.Finished, `SELECT COUNT(*) FROM outpost_tasks x WHERE x.archived_at >= ? AND x.archived_at <= ?` + on("x.workspace_id"), nil},
		{&s.Items.Created, `SELECT COUNT(*) FROM outpost_items i WHERE i.created_at >= ? AND i.created_at <= ?` + on("i.workspace_id"), nil},
		{&s.Items.Done, movesTo, []any{items.StateDone, "", ""}},
		{&s.Items.Abandoned, movesTo, []any{items.StateAbandoned, "", ""}},
		{&s.Items.Reverted, movesTo, []any{items.StatePlanning, items.EventReverted, items.EventReverted}},
		{&s.Landings, `SELECT COUNT(*) FROM outpost_item_lands l JOIN outpost_items i ON i.number = l.item_number
			WHERE l.result = 'landed' AND l.created_at >= ? AND l.created_at <= ?` + on("i.workspace_id"), nil},
	}
	for _, q := range counts {
		args := append(append([]any{}, q.args...), from, to, ws, ws)
		query := q.query
		if q.args != nil {
			query += on("i.workspace_id")
		}
		if err := db.QueryRowContext(ctx, query, args...).Scan(q.into); err != nil {
			return Stats{}, err
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT COALESCE(u.user_id, ''), SUM(u.input_tokens), SUM(u.output_tokens)
		FROM outpost_turn_usage u JOIN outpost_tasks x ON x.number = u.task_number
		WHERE u.created_at >= ? AND u.created_at <= ?`+on("x.workspace_id")+` GROUP BY COALESCE(u.user_id, '')
		UNION ALL
		SELECT i.owner_id, SUM(e.input_tokens), SUM(e.output_tokens)
		FROM outpost_item_sessions e JOIN outpost_items i ON i.number = e.item_number
		WHERE COALESCE(e.ended_at, e.started_at) >= ? AND COALESCE(e.ended_at, e.started_at) <= ?`+on("i.workspace_id")+`
		GROUP BY i.owner_id`, from, to, ws, ws, from, to, ws, ws)
	if err != nil {
		return Stats{}, err
	}
	byUser := map[string]Tokens{}
	var order []string
	for rows.Next() {
		var user string
		var in, out int64
		if err := rows.Scan(&user, &in, &out); err != nil {
			rows.Close()
			return Stats{}, err
		}
		s.Tokens.Input += in
		s.Tokens.Output += out
		if user == "" {
			continue
		}
		if _, ok := byUser[user]; !ok {
			order = append(order, user)
		}
		t := byUser[user]
		byUser[user] = Tokens{Input: t.Input + in, Output: t.Output + out}
	}
	rows.Close()
	for _, id := range order {
		t := byUser[id]
		if t.Input+t.Output == 0 {
			continue
		}
		var m MemberUsed
		m.User.ID, m.Tokens = id, t
		if err := db.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, id).Scan(&m.User.Username); err != nil &&
			!errors.Is(err, sql.ErrNoRows) {
			return Stats{}, err
		}
		s.ByMember = append(s.ByMember, m)
	}
	sort.SliceStable(s.ByMember, func(i, j int) bool {
		a, b := s.ByMember[i], s.ByMember[j]
		if ta, tb := a.Tokens.Input+a.Tokens.Output, b.Tokens.Input+b.Tokens.Output; ta != tb {
			return ta > tb
		}
		return a.User.Username < b.User.Username
	})
	return s, nil
}

// movesTo counts the moves of items into a state, by an event when one is
// given, within the window.
const movesTo = `SELECT COUNT(*) FROM outpost_item_moves m JOIN outpost_items i ON i.number = m.item_number
	WHERE m.to_state = ? AND (? = '' OR m.event = ?) AND m.at >= ? AND m.at <= ?`

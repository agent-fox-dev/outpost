// Package brief tells each member, once a day at the time they set, what
// finished, what waits for them and what was spent over the 24 hours
// before; it answers the same, and the team's numbers, on demand.
package brief

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/notify"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// Tick is how often the briefs due are sent.
const Tick = time.Minute

// Window is how far back a brief looks.
const Window = 24 * time.Hour

// The refusals of PATCH /me/brief.
const (
	MsgBadTime = "time must be HH:MM"
	msgBadZone = "unknown time zone "
)

// Options configure the handlers and their loop.
type Options struct {
	// Tick is how often the briefs due are sent; zero means Tick, and a
	// negative one runs no loop, leaving the briefs to RunOnce.
	Tick time.Duration
	// Now is the server's clock; nil means time.Now.
	Now func() time.Time
	// Logger is the server's logger; nil means slog.Default().
	Logger *slog.Logger
}

// Handlers serves the brief and stats routes and sends the briefs.
type Handlers struct {
	DB      *apikit.DB
	TeamID  string
	Options Options

	mu   sync.Mutex
	stop chan struct{}
	done chan struct{}
}

func (h *Handlers) log() *slog.Logger {
	if h.Options.Logger != nil {
		return h.Options.Logger
	}
	return slog.Default()
}

func (h *Handlers) now() time.Time {
	if h.Options.Now != nil {
		return h.Options.Now().UTC()
	}
	return time.Now().UTC()
}

// Register mounts the brief's routes on the personal group, PATCH
// /me/brief, GET /me/brief/settings and GET /me/brief, and GET /stats on
// the API group, behind membership.
func (h *Handlers) Register(me, api *echo.Group) {
	me.PATCH("/brief", h.patch)
	me.GET("/brief/settings", h.settings)
	me.GET("/brief", h.get)
	api.GET("/stats", h.stats, team.RequireMember(h.DB.SqlDB, h.TeamID))
}

// Start runs RunOnce now, then every Tick until Stop; a negative Tick
// runs nothing.
func (h *Handlers) Start() {
	if h.Options.Tick < 0 {
		return
	}
	tick := h.Options.Tick
	if tick == 0 {
		tick = Tick
	}
	h.mu.Lock()
	if h.stop != nil {
		h.mu.Unlock()
		return
	}
	h.stop, h.done = make(chan struct{}), make(chan struct{})
	stop, done := h.stop, h.done
	h.mu.Unlock()
	go func() {
		defer close(done)
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			h.RunOnce(context.Background())
			select {
			case <-stop:
				return
			case <-t.C:
			}
		}
	}()
}

// Stop stops the loop and waits for it.
func (h *Handlers) Stop() {
	h.mu.Lock()
	stop, done := h.stop, h.done
	h.stop = nil
	h.mu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	<-done
}

// stored is a member's stored brief.
type stored struct {
	user     string
	settings Settings
	lastSent time.Time
}

// RunOnce sends every brief due now: its notification of type brief, and
// its last sent time, in one transaction each.
func (h *Handlers) RunOnce(ctx context.Context) {
	now := h.now()
	rows, err := h.DB.SqlDB.QueryContext(ctx, `SELECT user_id, time, tz, COALESCE(last_sent_at, '') FROM outpost_brief_settings
		WHERE time IS NOT NULL`)
	if err != nil {
		h.log().Warn("brief: reading the briefs", "error", err)
		return
	}
	var due []stored
	for rows.Next() {
		var s stored
		var last string
		if err := rows.Scan(&s.user, &s.settings.Time, &s.settings.TZ, &last); err != nil {
			h.log().Warn("brief: reading a brief", "error", err)
			continue
		}
		if last != "" {
			s.lastSent, _ = time.Parse(audit.TimeLayout, last)
		}
		if Due(s.settings, s.lastSent, now) {
			due = append(due, s)
		}
	}
	rows.Close()
	for _, s := range due {
		if err := h.send(ctx, s, now); err != nil {
			h.log().Warn("brief: sending a brief", "user", s.user, "error", err)
		}
	}
}

// send builds and sends the member's brief at now, once.
func (h *Handlers) send(ctx context.Context, s stored, now time.Time) error {
	b, err := Build(ctx, h.DB.SqlDB, s.user, now)
	if err != nil {
		return err
	}
	local := now.In(s.settings.location()).Format("2006-01-02")
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE outpost_brief_settings SET last_sent_at = ?
			WHERE user_id = ? AND COALESCE(last_sent_at, '') = ?`, stamp(now), s.user, stampOrEmpty(s.lastSent))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		return notify.Notify(ctx, tx, notify.Event{Type: notify.TypeBrief, Title: "Your brief for " + local,
			Body: b.Text, Link: "/me/brief"}, []string{s.user})
	})
}

func stamp(t time.Time) string { return t.UTC().Format(audit.TimeLayout) }

func stampOrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return stamp(t)
}

// Finished is something of the member's that finished in the window: a
// task's turns ("3 turns finished") or an item's move (done, landed,
// reverted or abandoned).
type Finished struct {
	Kind   string `json:"kind"`
	Number int64  `json:"number"`
	What   string `json:"what"`
}

// Waiting is an open ask addressed to the member.
type Waiting struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Title string `json:"title"`
}

// Spending is the tokens of one task or item.
type Spending struct {
	Kind   string `json:"kind"`
	Ref    int64  `json:"ref"`
	Tokens int64  `json:"tokens"`
}

// Spent is the tokens of the turns run on the member's accounts and of
// their items' sessions.
type Spent struct {
	InputTokens  int64      `json:"input_tokens"`
	OutputTokens int64      `json:"output_tokens"`
	By           []Spending `json:"by"`
}

// Brief is a member's brief over the window [From, To].
type Brief struct {
	From     string     `json:"from"`
	To       string     `json:"to"`
	Text     string     `json:"text"`
	Finished []Finished `json:"finished"`
	Waiting  []Waiting  `json:"waiting"`
	Spent    Spent      `json:"spent"`
}

// itemFinished names the moves a brief tells of, by their state after.
var itemFinished = map[string]string{
	items.StateDone:      "done",
	items.StateVerifying: "landed",
	items.StateAbandoned: "abandoned",
}

// Build is the member's brief at now over the 24 hours before: the
// member's tasks that finished turns, and items moved to done, verifying
// (landed), planning by a revert or abandoned; the open asks addressed to
// them; the tokens of the turns run on their accounts and of their items'
// sessions.
func Build(ctx context.Context, db *sql.DB, userID string, now time.Time) (Brief, error) {
	from, to := stamp(now.Add(-Window)), stamp(now)
	b := Brief{From: from, To: to, Finished: []Finished{}, Waiting: []Waiting{}, Spent: Spent{By: []Spending{}}}

	turns, err := db.QueryContext(ctx, `SELECT u.task_number, COUNT(*) FROM outpost_turn_usage u
		JOIN outpost_tasks x ON x.number = u.task_number
		WHERE x.owner_id = ? AND u.created_at >= ? AND u.created_at <= ? GROUP BY u.task_number ORDER BY u.task_number`, userID, from, to)
	if err != nil {
		return Brief{}, err
	}
	for turns.Next() {
		var n, count int64
		if err := turns.Scan(&n, &count); err != nil {
			turns.Close()
			return Brief{}, err
		}
		what := fmt.Sprintf("%d turns finished", count)
		if count == 1 {
			what = "1 turn finished"
		}
		b.Finished = append(b.Finished, Finished{Kind: "task", Number: n, What: what})
	}
	turns.Close()

	moves, err := db.QueryContext(ctx, `SELECT m.item_number, m.to_state, m.event FROM outpost_item_moves m
		JOIN outpost_items i ON i.number = m.item_number
		WHERE i.owner_id = ? AND m.at >= ? AND m.at <= ? ORDER BY m.item_number, m.at, m.rowid`, userID, from, to)
	if err != nil {
		return Brief{}, err
	}
	for moves.Next() {
		var n int64
		var state, event string
		if err := moves.Scan(&n, &state, &event); err != nil {
			moves.Close()
			return Brief{}, err
		}
		what := itemFinished[state]
		if state == items.StatePlanning && event == items.EventReverted {
			what = "reverted"
		}
		if what != "" {
			b.Finished = append(b.Finished, Finished{Kind: "item", Number: n, What: what})
		}
	}
	moves.Close()

	open, err := db.QueryContext(ctx, `SELECT a.type, a.id, a.text FROM outpost_asks a
		WHERE a.state = ? AND a.to_id = ? AND NOT EXISTS
		(SELECT 1 FROM outpost_tasks x WHERE x.number = a.task_number AND x.archived_at IS NOT NULL)
		ORDER BY a.created_at, a.rowid`, asks.StateOpen, userID)
	if err != nil {
		return Brief{}, err
	}
	for open.Next() {
		var w Waiting
		if err := open.Scan(&w.Type, &w.ID, &w.Title); err != nil {
			open.Close()
			return Brief{}, err
		}
		b.Waiting = append(b.Waiting, w)
	}
	open.Close()

	if b.Spent, err = spentBy(ctx, db, userID, from, to); err != nil {
		return Brief{}, err
	}
	b.Text = b.text()
	return b, nil
}

// spentBy is the tokens of the turns run on the member's accounts and of
// the sessions of their items in the window.
func spentBy(ctx context.Context, db *sql.DB, userID, from, to string) (Spent, error) {
	s := Spent{By: []Spending{}}
	rows, err := db.QueryContext(ctx, `SELECT 'task', task_number, SUM(input_tokens), SUM(output_tokens) FROM outpost_turn_usage
		WHERE user_id = ? AND created_at >= ? AND created_at <= ? GROUP BY task_number
		UNION ALL
		SELECT 'item', s.item_number, SUM(s.input_tokens), SUM(s.output_tokens) FROM outpost_item_sessions s
		JOIN outpost_items i ON i.number = s.item_number
		WHERE i.owner_id = ? AND COALESCE(s.ended_at, s.started_at) >= ? AND COALESCE(s.ended_at, s.started_at) <= ?
		GROUP BY s.item_number`, userID, from, to, userID, from, to)
	if err != nil {
		return Spent{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var sp Spending
		var in, out int64
		if err := rows.Scan(&sp.Kind, &sp.Ref, &in, &out); err != nil {
			return Spent{}, err
		}
		sp.Tokens = in + out
		s.InputTokens += in
		s.OutputTokens += out
		s.By = append(s.By, sp)
	}
	sort.SliceStable(s.By, func(i, j int) bool {
		if s.By[i].Kind != s.By[j].Kind {
			return s.By[i].Kind == "task"
		}
		return s.By[i].Ref < s.By[j].Ref
	})
	return s, rows.Err()
}

// text is the brief as the notification's body.
func (b Brief) text() string {
	lines := []string{"Finished:"}
	for _, f := range b.Finished {
		lines = append(lines, fmt.Sprintf("%s %d: %s", f.Kind, f.Number, f.What))
	}
	if len(b.Finished) == 0 {
		lines = append(lines, "nothing")
	}
	lines = append(lines, fmt.Sprintf("Needs you: %d", len(b.Waiting)),
		fmt.Sprintf("Spent: %d tokens", b.Spent.InputTokens+b.Spent.OutputTokens))
	return strings.Join(lines, "\n")
}

// load reads the member's settings and last sent time; off and UTC for a
// member who never set them.
func load(ctx context.Context, db *sql.DB, userID string) (*string, string, error) {
	var t sql.NullString
	tz := "UTC"
	err := db.QueryRowContext(ctx, `SELECT time, tz FROM outpost_brief_settings WHERE user_id = ?`, userID).Scan(&t, &tz)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "UTC", nil
	}
	if err != nil {
		return nil, "", err
	}
	if !t.Valid {
		return nil, tz, nil
	}
	return &t.String, tz, nil
}

// settingsView is the settings as the API answers them.
type settingsView struct {
	Time *string `json:"time"`
	TZ   string  `json:"tz"`
}

// settings serves GET /me/brief/settings.
func (h *Handlers) settings(c echo.Context) error {
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	t, tz, err := load(c.Request().Context(), h.DB.SqlDB, me)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, settingsView{Time: t, TZ: tz})
}

// patch serves PATCH /me/brief {time, tz}: time HH:MM, or null to turn
// the brief off, checked first; tz a known time zone, kept when absent
// (UTC when never set).
func (h *Handlers) patch(c echo.Context) error {
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	fields, err := team.ReadObject(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	t, tz, err := load(ctx, h.DB.SqlDB, me)
	if err != nil {
		return err
	}
	if raw, ok := fields["time"]; ok {
		if string(raw) == "null" {
			t = nil
		} else {
			var v string
			if json.Unmarshal(raw, &v) != nil {
				return echo.NewHTTPError(http.StatusBadRequest, MsgBadTime)
			}
			if _, _, ok := clockOf(v); !ok {
				return echo.NewHTTPError(http.StatusBadRequest, MsgBadTime)
			}
			t = &v
		}
	}
	if raw, ok := fields["tz"]; ok {
		var v string
		if json.Unmarshal(raw, &v) != nil {
			return echo.NewHTTPError(http.StatusBadRequest, msgBadZone+string(raw))
		}
		if _, err := time.LoadLocation(v); err != nil || v == "" || v == "Local" {
			return echo.NewHTTPError(http.StatusBadRequest, msgBadZone+v)
		}
		tz = v
	}
	if _, err := h.DB.SqlDB.ExecContext(ctx, `INSERT INTO outpost_brief_settings (user_id, time, tz) VALUES (?, ?, ?)
		ON CONFLICT (user_id) DO UPDATE SET time = excluded.time, tz = excluded.tz`, me, t, tz); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, settingsView{Time: t, TZ: tz})
}

// get serves GET /me/brief: the caller's brief now.
func (h *Handlers) get(c echo.Context) error {
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	b, err := Build(c.Request().Context(), h.DB.SqlDB, me, h.now())
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, b)
}

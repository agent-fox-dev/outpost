package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// The states of a check-in.
const (
	CheckinScheduled = "scheduled"
	CheckinDone      = "done"
	CheckinCancelled = "cancelled"
)

// The limits of a check-in: at most CheckinAhead ahead, repeating at most
// every CheckinMinEvery minutes for at most CheckinAhead from its creation,
// with a note of 1 to maxNoteRunes characters.
const (
	CheckinAhead    = 7 * 24 * time.Hour
	CheckinMinEvery = 5
	maxNoteRunes    = 2000
)

// The refusals of the check-in endpoints.
const (
	MsgCheckinNotFound = "check-in not found"
	MsgAtOrIn          = "give either at or in_minutes"
	MsgInMinutes       = "in_minutes must be at least 1"
	MsgUntilAlone      = "until applies to a repeating check-in"
	MsgBadNote         = "note must be 1 to 2000 characters"
	MsgBadAt           = "at must be an RFC 3339 time"
	MsgBadUntil        = "until must be an RFC 3339 time"
	MsgBadEvery        = "every_minutes must be a whole number of minutes"
	MsgInThePast       = "a check-in must be in the future"
	MsgTooFarAhead     = "a check-in can be at most 7 days ahead"
	MsgTooOften        = "a check-in can repeat at most every 5 minutes"
	MsgTooLong         = "a check-in can repeat for at most 7 days"
	MsgUntilBefore     = "until must be after the first time"
)

// Checkin is a check-in as the API answers it.
type Checkin struct {
	ID           int64   `json:"id"`
	NextAt       string  `json:"next_at"`
	EveryMinutes *int    `json:"every_minutes"`
	Until        *string `json:"until"`
	Note         string  `json:"note"`
	State        string  `json:"state"`
	CreatedAt    string  `json:"created_at"`
}

const checkinColumns = `id, next_at, every_minutes, until, note, state, created_at`

// checkinPrefix starts the message a check-in delivers.
const checkinPrefix = "Check-in: "

func scanCheckin(row scanner) (Checkin, error) {
	var c Checkin
	var every sql.NullInt64
	var until sql.NullString
	if err := row.Scan(&c.ID, &c.NextAt, &every, &until, &c.Note, &c.State, &c.CreatedAt); err != nil {
		return c, err
	}
	if every.Valid {
		m := int(every.Int64)
		c.EveryMinutes = &m
	}
	if until.Valid {
		c.Until = &until.String
	}
	return c, nil
}

// checkinRequest is a check-in body, once checked.
type checkinRequest struct {
	first time.Time
	every int // 0 for a single check-in
	until time.Time
	note  string
}

// present reports whether the body has the field with a value other than
// null.
func present(fields map[string]json.RawMessage, key string) bool {
	raw, ok := fields[key]
	return ok && string(raw) != "null"
}

// readCheckin checks a check-in body at now: its shape first (exactly one
// of at and in_minutes, in_minutes at least 1, until only with
// every_minutes, the note), then its times. It stores nothing.
func readCheckin(fields map[string]json.RawMessage, now time.Time) (*checkinRequest, error) {
	hasAt, hasIn := present(fields, "at"), present(fields, "in_minutes")
	if hasAt == hasIn {
		return nil, bad(MsgAtOrIn)
	}
	var in int
	if hasIn && (json.Unmarshal(fields["in_minutes"], &in) != nil || in < 1) {
		return nil, bad(MsgInMinutes)
	}
	hasEvery, hasUntil := present(fields, "every_minutes"), present(fields, "until")
	if hasUntil && !hasEvery {
		return nil, bad(MsgUntilAlone)
	}
	note, _, ok := text(fields, "note")
	if !ok || note == "" || utf8.RuneCountInString(note) > maxNoteRunes {
		return nil, bad(MsgBadNote)
	}

	c := &checkinRequest{note: note}
	if hasAt {
		var s string
		if json.Unmarshal(fields["at"], &s) != nil {
			return nil, bad(MsgBadAt)
		}
		at, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return nil, bad(MsgBadAt)
		}
		c.first = at.UTC()
	} else {
		c.first = now.Add(time.Duration(in) * time.Minute)
	}
	if !c.first.After(now) {
		return nil, bad(MsgInThePast)
	}
	if c.first.After(now.Add(CheckinAhead)) {
		return nil, bad(MsgTooFarAhead)
	}
	if !hasEvery {
		return c, nil
	}
	if json.Unmarshal(fields["every_minutes"], &c.every) != nil {
		return nil, bad(MsgBadEvery)
	}
	if c.every < CheckinMinEvery {
		return nil, bad(MsgTooOften)
	}
	c.until = now.Add(CheckinAhead)
	if hasUntil {
		var s string
		if json.Unmarshal(fields["until"], &s) != nil {
			return nil, bad(MsgBadUntil)
		}
		until, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return nil, bad(MsgBadUntil)
		}
		c.until = until.UTC()
	}
	if c.until.After(now.Add(CheckinAhead)) {
		return nil, bad(MsgTooLong)
	}
	if c.until.Before(c.first) {
		return nil, bad(MsgUntilBefore)
	}
	return c, nil
}

// format is a time as the check-ins keep it.
func format(t time.Time) string { return t.UTC().Format(audit.TimeLayout) }

// scheduleCheckin serves POST /tasks/:n/checkins: the task's owner, or its
// agent, schedules a check-in, which delivers "Check-in: <note>" to the
// task when it falls due.
func (h *Handlers) scheduleCheckin(c echo.Context) error {
	t, err := h.at(c, RoleDriver)
	if err != nil {
		return err
	}
	fields, err := team.ReadObject(c)
	if err != nil {
		return err
	}
	now := h.Runner.now()
	req, err := readCheckin(fields, now)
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
	var every, until any
	if req.every > 0 {
		every, until = req.every, format(req.until)
	}
	ctx := c.Request().Context()
	res, err := h.DB.SqlDB.ExecContext(ctx,
		`INSERT INTO outpost_checkins (task_number, next_at, every_minutes, until, note, state, created_at, created_by)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		t.number, format(req.first), every, until, req.note, CheckinScheduled, format(now), me)
	if err != nil {
		return fmt.Errorf("storing the check-in: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	ci, err := scanCheckin(h.DB.SqlDB.QueryRowContext(ctx, `SELECT `+checkinColumns+` FROM outpost_checkins WHERE id = ?`, id))
	if err != nil {
		return err
	}
	return c.JSON(http.StatusCreated, ci)
}

// listCheckins serves GET /tasks/:n/checkins: the task's scheduled
// check-ins, or with ?all=true all of them, by next time, then id.
func (h *Handlers) listCheckins(c echo.Context) error {
	t, err := h.at(c, RoleWatcher)
	if err != nil {
		return err
	}
	query := `SELECT ` + checkinColumns + ` FROM outpost_checkins WHERE task_number = ?`
	args := []any{t.number}
	if c.QueryParam("all") != "true" {
		query += ` AND state = ?`
		args = append(args, CheckinScheduled)
	}
	rows, err := h.DB.SqlDB.QueryContext(c.Request().Context(), query+` ORDER BY next_at, id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []Checkin{}
	for rows.Next() {
		ci, err := scanCheckin(rows)
		if err != nil {
			return err
		}
		out = append(out, ci)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string][]Checkin{"checkins": out})
}

// cancelCheckin serves DELETE /tasks/:n/checkins/:id: a scheduled
// check-in of the task is cancelled and never delivered. An id that names
// no check-in of the task answers 404 MsgCheckinNotFound.
func (h *Handlers) cancelCheckin(c echo.Context) error {
	t, err := h.at(c, RoleDriver)
	if err != nil {
		return err
	}
	notFound := echo.NewHTTPError(http.StatusNotFound, MsgCheckinNotFound)
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return notFound
	}
	ctx := c.Request().Context()
	var state string
	err = h.DB.SqlDB.QueryRowContext(ctx, `SELECT state FROM outpost_checkins WHERE id = ? AND task_number = ?`, id, t.number).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound
	}
	if err != nil {
		return err
	}
	if _, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_checkins SET state = ? WHERE id = ? AND state = ?`,
		CheckinCancelled, id, CheckinScheduled); err != nil {
		return err
	}
	return c.NoContent(http.StatusNoContent)
}

// dueCheckin is a scheduled check-in as the check-in loop reads it.
type dueCheckin struct {
	id, task int64
	next     time.Time
	every    sql.NullInt64
	until    sql.NullString
	note     string
}

// RunCheckins delivers every scheduled check-in whose next time is not
// after Options.Now, by next time, then id: "Check-in: <note>" is sent
// through SendSystem with the reason "a check-in", and then a repeating
// check-in moves to its first time after now on its repeat, or is done
// when that time would be after its until (a time equal to until is still
// delivered); a single one is done. It runs every Options.CheckinTick, and
// once when the server starts, so that a check-in that fell due while the
// server was down is delivered once.
func (r *Runner) RunCheckins(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx)
	now := r.now()
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, task_number, next_at, every_minutes, until, note FROM outpost_checkins
		  WHERE state = ? ORDER BY next_at, id`, CheckinScheduled)
	if err != nil {
		return err
	}
	var due []dueCheckin
	for rows.Next() {
		var d dueCheckin
		var next string
		if err := rows.Scan(&d.id, &d.task, &next, &d.every, &d.until, &d.note); err != nil {
			rows.Close()
			return err
		}
		if d.next, err = time.Parse(audit.TimeLayout, next); err != nil {
			rows.Close()
			return fmt.Errorf("check-in %d: next_at %q: %w", d.id, next, err)
		}
		if !d.next.After(now) {
			due = append(due, d)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	for _, d := range due {
		if err := r.SendSystem(ctx, d.task, checkinPrefix+d.note, "a check-in"); err != nil {
			if errors.Is(err, errStopping) {
				return err
			}
			errs = append(errs, fmt.Errorf("check-in %d of task %d: %w", d.id, d.task, err))
		}
		state, next := CheckinDone, d.next
		if d.every.Valid {
			next = nextAfter(d.next, time.Duration(d.every.Int64)*time.Minute, now)
			state = CheckinScheduled
			if until, err := time.Parse(audit.TimeLayout, d.until.String); err != nil || next.After(until) {
				state = CheckinDone
			}
		}
		if err := r.exec(ctx, `UPDATE outpost_checkins SET state = ?, next_at = ? WHERE id = ? AND state = ?`,
			state, format(next), d.id, CheckinScheduled); err != nil {
			if errors.Is(err, errStopping) {
				return err
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// nextAfter is the first time after now of the repeat every from next.
func nextAfter(next time.Time, every time.Duration, now time.Time) time.Time {
	k := now.Sub(next)/every + 1
	return next.Add(k * every)
}

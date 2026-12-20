// Package audit records who changed the team's access, keys and secrets,
// serves the log to Admins and removes entries older than a year.
//
// A change records its entry with Record inside its own transaction, after
// its own write succeeded, so that the change and its entry commit or roll
// back together. An entry's details never hold a secret or credential
// value. The package imports neither the team nor the stores that record
// into it, so that each of them can.
package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"
)

// PruneEvery is how often a running server removes old entries.
const PruneEvery = 24 * time.Hour

// Retention is how long an entry is kept.
const Retention = 365 * 24 * time.Hour

// TimeLayout is the layout of an entry's time: RFC 3339 UTC with
// milliseconds.
const TimeLayout = "2006-01-02T15:04:05.000Z07:00"

// The kinds of actor.
const (
	ActorMember     = "member"
	ActorAdminToken = "admin_token"
)

// The audited actions.
const (
	ActionInviteCreate  = "invite.create"
	ActionInviteRevoke  = "invite.revoke"
	ActionInviteAccept  = "invite.accept"
	ActionMemberRole    = "member.role"
	ActionMemberRemove  = "member.remove"
	ActionTeamKeyAdd    = "team_key.add"
	ActionTeamKeyRemove = "team_key.remove"
	ActionSecretSet     = "secret.set"
	ActionSecretDelete  = "secret.delete"
	// ActionWorkspaceAcceptWeakPolicy is an Admin registering a GitHub
	// workspace whose branch protection lacks Outpost's checks for work
	// items all the same.
	ActionWorkspaceAcceptWeakPolicy = "workspace.accept_weak_policy"
	// ActionSecretUse is a task's session receiving a secret.
	ActionSecretUse = "secret.use"
	// ActionTeamAccountUse is a task's session running on a team key.
	ActionTeamAccountUse = "team_account.use"
)

// The kinds of subject.
const (
	SubjectInvite       = "invite"
	SubjectMember       = "member"
	SubjectTeamKey      = "team_key"
	SubjectMemberSecret = "member_secret"
	SubjectTeamSecret   = "team_secret"
	SubjectWorkspace    = "workspace"
)

// The refusals of GET /team/audit.
const (
	MsgBadLimit  = "limit must be 1 to 500"
	MsgBadSince  = "since must be an RFC 3339 time"
	MsgBadUntil  = "until must be an RFC 3339 time"
	MsgBadBefore = "before must be an entry id"
)

const (
	defaultLimit = 100
	maxLimit     = 500
)

// Actor is who made a change: a member, by user id, or the admin token,
// whose id is empty.
type Actor struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// Entry is a change to record. A zero At means now.
type Entry struct {
	At          time.Time
	Actor       Actor
	Action      string
	SubjectKind string
	SubjectID   string
	Details     map[string]any
}

// Record stores the entry inside the change's transaction. Its error must
// fail the change.
func Record(ctx context.Context, tx *sql.Tx, e Entry) error {
	at := e.At
	if at.IsZero() {
		at = time.Now()
	}
	details := e.Details
	if details == nil {
		details = map[string]any{}
	}
	b, err := json.Marshal(details)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO outpost_audit (at, actor_kind, actor_id, action, subject_kind, subject_id, details)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		at.UTC().Format(TimeLayout), e.Actor.Kind, e.Actor.ID, e.Action, e.SubjectKind, e.SubjectID, string(b),
	)
	return err
}

// ActorFrom is the actor of the request's credential: the admin token, or
// the member whose API key or PAT it is. A person accepting an invite is
// named by their user id although they are not a member yet.
func ActorFrom(c echo.Context) Actor {
	info := apikit.GetAuthInfo(c)
	if info != nil && info.CredentialType == "admin_token" {
		return Actor{Kind: ActorAdminToken, ID: ""}
	}
	var id string
	if info != nil {
		id = info.UserID
	}
	return Actor{Kind: ActorMember, ID: id}
}

// Prune removes the entries older than Retention before now and keeps the
// others.
func Prune(ctx context.Context, db *sql.DB, now time.Time) error {
	cutoff := now.Add(-Retention).UTC().Format(TimeLayout)
	_, err := db.ExecContext(ctx, `DELETE FROM outpost_audit WHERE at < ?`, cutoff)
	return err
}

// StartPruner runs Prune at the time now gives every interval, until ctx
// ends or stop is called. stop waits for a running prune to finish and may
// be called more than once. An interval that is not positive is
// PruneEvery.
func StartPruner(ctx context.Context, db *sql.DB, every time.Duration, now func() time.Time) (stop func()) {
	if every <= 0 {
		every = PruneEvery
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := Prune(ctx, db, now()); err != nil && ctx.Err() == nil {
					slog.Warn("pruning the audit log", "error", err)
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}

// Subject is what a change was made to.
type Subject struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// Logged is an entry as GET /team/audit answers it.
type Logged struct {
	ID      int64           `json:"id"`
	At      string          `json:"at"`
	Actor   Actor           `json:"actor"`
	Action  string          `json:"action"`
	Subject Subject         `json:"subject"`
	Details json.RawMessage `json:"details"`
}

// Page is the answer of GET /team/audit: entries newest first, and the id
// to page from when more remain, else null.
type Page struct {
	Entries    []Logged `json:"entries"`
	NextBefore *int64   `json:"next_before"`
}

// Query selects entries: each field that is set narrows the selection.
// Since and Until are inclusive; Before selects ids lower than it.
type Query struct {
	Action string
	Actor  string
	Since  string
	Until  string
	Before int64
	Limit  int
}

// parseQuery validates the request's query string.
func parseQuery(c echo.Context) (Query, string) {
	q := Query{
		Action: c.QueryParam("action"),
		Actor:  c.QueryParam("actor"),
		Limit:  defaultLimit,
	}
	if v := c.QueryParam("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxLimit {
			return q, MsgBadLimit
		}
		q.Limit = n
	}
	if v := c.QueryParam("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return q, MsgBadSince
		}
		// An entry's time has milliseconds: the first one not before since.
		ms := t.Truncate(time.Millisecond)
		if ms.Before(t) {
			ms = ms.Add(time.Millisecond)
		}
		q.Since = ms.UTC().Format(TimeLayout)
	}
	if v := c.QueryParam("until"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return q, MsgBadUntil
		}
		q.Until = t.Truncate(time.Millisecond).UTC().Format(TimeLayout)
	}
	if v := c.QueryParam("before"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			return q, MsgBadBefore
		}
		q.Before = n
	}
	return q, ""
}

// Read answers the entries the query selects, newest first.
func Read(ctx context.Context, db *sql.DB, q Query) (Page, error) {
	var where []string
	var args []any
	if q.Action != "" {
		where = append(where, "action = ?")
		args = append(args, q.Action)
	}
	if q.Actor != "" {
		where = append(where, "actor_id = ?")
		args = append(args, q.Actor)
	}
	if q.Since != "" {
		where = append(where, "at >= ?")
		args = append(args, q.Since)
	}
	if q.Until != "" {
		where = append(where, "at <= ?")
		args = append(args, q.Until)
	}
	if q.Before > 0 {
		where = append(where, "id < ?")
		args = append(args, q.Before)
	}
	stmt := `SELECT id, at, actor_kind, actor_id, action, subject_kind, subject_id, details FROM outpost_audit`
	if len(where) > 0 {
		stmt += " WHERE " + strings.Join(where, " AND ")
	}
	// One row more than the limit says whether more remain.
	stmt += " ORDER BY id DESC LIMIT ?"
	args = append(args, q.Limit+1)

	rows, err := db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return Page{}, err
	}
	defer rows.Close()
	p := Page{Entries: []Logged{}}
	for rows.Next() {
		var l Logged
		var details string
		if err := rows.Scan(&l.ID, &l.At, &l.Actor.Kind, &l.Actor.ID, &l.Action, &l.Subject.Kind, &l.Subject.ID, &details); err != nil {
			return Page{}, err
		}
		l.Details = json.RawMessage(details)
		p.Entries = append(p.Entries, l)
	}
	if err := rows.Err(); err != nil {
		return Page{}, err
	}
	if len(p.Entries) > q.Limit {
		p.Entries = p.Entries[:q.Limit]
		next := p.Entries[q.Limit-1].ID
		p.NextBefore = &next
	}
	return p, nil
}

// ReadHandler serves GET /team/audit. It decides nothing about the caller:
// it is mounted behind the Admin check.
func ReadHandler(db *sql.DB) echo.HandlerFunc {
	return func(c echo.Context) error {
		q, refusal := parseQuery(c)
		if refusal != "" {
			return apikit.WriteAPIError(c, http.StatusBadRequest, refusal)
		}
		p, err := Read(c.Request().Context(), db, q)
		if err != nil {
			return err
		}
		return c.JSON(http.StatusOK, p)
	}
}

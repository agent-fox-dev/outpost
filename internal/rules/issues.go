package rules

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// IssueTick is how often the issue updates due are sent.
const IssueTick = 30 * time.Second

// issueRetries are when a failed issue update is tried again, after its
// first attempt; after the last it fails with a notice on the item.
var issueRetries = []time.Duration{2 * time.Minute, 5 * time.Minute, 10 * time.Minute}

// What an issue is told of an item's move.
const (
	toldPlans     = "plans"
	toldDone      = "done"
	toldReverted  = "reverted"
	toldAbandoned = "abandoned"
)

// The kinds of issue update.
const (
	updateComment = "comment"
	updateClose   = "close"
)

func init() {
	items.OnState(issueMoved)
}

// issueMoved queues what the item's issue is told of a move: its plan
// approved (planning -approved-> ready), done, reverted or abandoned. The
// callback runs inside the moving transaction, so a goroutine queues it
// once that commits. A move with no database in its context is not told.
func issueMoved(ctx context.Context, n int64, from, to, event string) {
	var what string
	switch {
	case from == items.StatePlanning && event == items.EventApproved && to == items.StateReady:
		what = toldPlans
	case to == items.StateDone:
		what = toldDone
	case event == items.EventReverted:
		what = toldReverted
	case to == items.StateAbandoned:
		what = toldAbandoned
	default:
		return
	}
	db := tasks.DB(ctx)
	if db == nil {
		return
	}
	at := clock.From(ctx)().UTC()
	go func() {
		if err := queueIssue(context.WithoutCancel(ctx), db, n, what, at); err != nil {
			slog.Warn("rules: queueing an issue update", "item", n, "error", err)
		}
	}()
}

// told is an item as its issue is told of it.
type told struct {
	hub       string
	issue     sql.NullString
	change    sql.NullString
	landed    string
	abandonBy string
}

// queueIssue queues the update of item n's issue for what it was told at
// at: none for an item without an issue or on plain Git, and the plan's
// comment once per item. GitHub's done is a comment whose close is queued
// once it is sent; Parley's is one close carrying the comment.
func queueIssue(ctx context.Context, db *sql.DB, n int64, what string, at time.Time) error {
	return events.WithTx(ctx, db, func(tx *sql.Tx) error {
		// A write first: it waits for the moving transaction to commit, so
		// the reads after it see the move.
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET abandoned_by = abandoned_by WHERE number = ?`, n); err != nil {
			return err
		}
		var it told
		err := tx.QueryRowContext(ctx, `SELECT w.hub, i.issue, i.change, i.landed_sha, i.abandoned_by
			FROM outpost_items i JOIN outpost_workspaces w ON w.id = i.workspace_id WHERE i.number = ?`, n).
			Scan(&it.hub, &it.issue, &it.change, &it.landed, &it.abandonBy)
		if err != nil || !it.issue.Valid || it.hub == hub.KindGit {
			return err
		}
		var ref struct {
			Number int64 `json:"number"`
		}
		if json.Unmarshal([]byte(it.issue.String), &ref) != nil || ref.Number == 0 {
			return nil
		}
		var change struct {
			Number int `json:"number"`
		}
		if it.change.Valid {
			_ = json.Unmarshal([]byte(it.change.String), &change)
		}
		kind, thenClose := updateComment, false
		var body string
		switch what {
		case toldPlans:
			var sent int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM outpost_issue_updates WHERE item_number = ? AND told = ?`,
				n, toldPlans).Scan(&sent); err != nil || sent > 0 {
				return err
			}
			body = fmt.Sprintf("Outpost item %d plans this", n)
			if change.Number != 0 {
				body += fmt.Sprintf(": change %d", change.Number)
			}
		case toldDone:
			body = fmt.Sprintf("Done in change %d, commit %s", change.Number, short(it.landed))
			if it.hub == hub.KindGitHub {
				thenClose = true
			} else {
				kind = updateClose
			}
		case toldReverted:
			body = "Reverted: the health check failed on " + short(it.landed)
		case toldAbandoned:
			by := "Outpost"
			if it.abandonBy != "" {
				_ = tx.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, it.abandonBy).Scan(&by)
			}
			body = "Abandoned by " + by
		}
		return queueUpdate(ctx, tx, n, ref.Number, what, kind, body, thenClose, at)
	})
}

// queueUpdate queues one update of the issue, due at at.
func queueUpdate(ctx context.Context, tx *sql.Tx, n, issue int64, what, kind, body string, thenClose bool, at time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO outpost_issue_updates (item_number, issue, told, kind, body, then_close,
		next_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		n, issue, what, kind, body, thenClose, stamp(at), stamp(at))
	return err
}

func stamp(t time.Time) string { return t.UTC().Format(audit.TimeLayout) }

// update is a queued issue update.
type update struct {
	id, item, issue  int64
	kind, body, told string
	thenClose        bool
	attempts         int
	firstAt          string
	workspaceID      string
}

// RunIssueUpdates sends the issue updates due at the context's clock: a
// comment, or a close (with its comment, or none). A sent comment that
// closes queues its close, sent at once. A failure is tried again 2, 5
// and 10 minutes after the first attempt, then fails, with the notice
// "issue <n> not updated: <reason>" on the item; the item itself is never
// held back.
func (h *Handlers) RunIssueUpdates(ctx context.Context) {
	h.issueMu.Lock()
	defer h.issueMu.Unlock()
	now := clock.From(ctx)().UTC()
	rows, err := h.DB.SqlDB.QueryContext(ctx, `SELECT u.id, u.item_number, u.issue, u.kind, u.body, u.told, u.then_close,
		u.attempts, COALESCE(u.first_at, ''), i.workspace_id
		FROM outpost_issue_updates u JOIN outpost_items i ON i.number = u.item_number
		WHERE u.state = 'pending' AND u.next_at <= ? ORDER BY u.id`, stamp(now))
	if err != nil {
		h.log().Warn("rules: reading the issue updates", "error", err)
		return
	}
	var due []update
	for rows.Next() {
		var u update
		if err := rows.Scan(&u.id, &u.item, &u.issue, &u.kind, &u.body, &u.told, &u.thenClose, &u.attempts, &u.firstAt,
			&u.workspaceID); err != nil {
			h.log().Warn("rules: reading an issue update", "error", err)
			continue
		}
		due = append(due, u)
	}
	rows.Close()
	hubs := map[string]hub.Hub{}
	for i := 0; i < len(due); i++ {
		u := due[i]
		err := h.sendUpdate(ctx, hubs, u)
		next, err := h.settleUpdate(ctx, u, err, now)
		if err != nil {
			h.log().Warn("rules: recording an issue update", "item", u.item, "error", err)
		}
		if next != nil {
			due = append(due, *next)
		}
	}
}

// sendUpdate sends u through its workspace's hub.
func (h *Handlers) sendUpdate(ctx context.Context, hubs map[string]hub.Hub, u update) error {
	hb, ok := hubs[u.workspaceID]
	if !ok {
		ws, err := workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, u.workspaceID)
		if err != nil {
			return err
		}
		if hb, err = h.OpenHub(ws.Spec); err != nil {
			return err
		}
		hubs[u.workspaceID] = hb
	}
	if u.kind == updateClose {
		return hb.CloseIssue(ctx, int(u.issue), u.body)
	}
	return hb.CommentIssue(ctx, int(u.issue), u.body)
}

// settleUpdate records u's attempt at now, which failed with sent or not:
// a comment that closes, once sent, answers its close to send next.
func (h *Handlers) settleUpdate(ctx context.Context, u update, sent error, now time.Time) (*update, error) {
	var next *update
	err := events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		first := u.firstAt
		if first == "" {
			first = stamp(now)
		}
		attempts := u.attempts + 1
		if sent == nil {
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_issue_updates SET state = 'sent', attempts = ?, first_at = ?
				WHERE id = ?`, attempts, first, u.id); err != nil {
				return err
			}
			if !u.thenClose {
				return nil
			}
			res, err := tx.ExecContext(ctx, `INSERT INTO outpost_issue_updates (item_number, issue, told, kind, body,
				next_at, created_at) VALUES (?, ?, ?, ?, '', ?, ?)`, u.item, u.issue, u.told, updateClose, stamp(now), stamp(now))
			if err != nil {
				return err
			}
			id, err := res.LastInsertId()
			next = &update{id: id, item: u.item, issue: u.issue, kind: updateClose, told: u.told, workspaceID: u.workspaceID}
			return err
		}
		if attempts > len(issueRetries) {
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_issue_updates SET state = 'failed', attempts = ?, first_at = ?,
				reason = ? WHERE id = ?`, attempts, first, sent.Error(), u.id); err != nil {
				return err
			}
			return nil
		}
		firstAt, err := time.Parse(audit.TimeLayout, first)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE outpost_issue_updates SET attempts = ?, first_at = ?, next_at = ?, reason = ?
			WHERE id = ?`, attempts, first, stamp(firstAt.Add(issueRetries[attempts-1])), sent.Error(), u.id)
		return err
	})
	if err == nil && sent != nil && u.attempts+1 > len(issueRetries) {
		err = items.AddNotice(ctx, h.DB.SqlDB, u.item, fmt.Sprintf("issue %d not updated: %s", u.issue, sent))
	}
	return next, err
}

// StartIssues sends the issue updates due now and then every tick, with
// the context's clock, until StopIssues; a negative tick runs nothing and
// zero means IssueTick.
func (h *Handlers) StartIssues(ctx context.Context, tick time.Duration) {
	if tick < 0 {
		return
	}
	if tick == 0 {
		tick = IssueTick
	}
	h.mu.Lock()
	if h.issueStop != nil {
		h.mu.Unlock()
		return
	}
	stop, done := make(chan struct{}), make(chan struct{})
	h.issueStop, h.issueDone = stop, done
	h.mu.Unlock()
	go func() {
		defer close(done)
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			h.RunIssueUpdates(ctx)
			select {
			case <-stop:
				return
			case <-t.C:
			}
		}
	}()
}

// StopIssues stops the issue loop and waits for it.
func (h *Handlers) StopIssues() {
	h.mu.Lock()
	stop, done := h.issueStop, h.issueDone
	h.issueStop = nil
	h.mu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	<-done
}

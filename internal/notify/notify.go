// Package notify tells members what needs them while they are away: each
// notification is an event on the member's own stream, and a delivery to
// the member's webhook when they set one for its type; a workspace turning
// red or held, and each decision, also runs the server's notify command.
// Deliveries are made by the Worker, never by the change that caused them.
package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/google/uuid"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/events"
)

// The types of notification.
const (
	TypeRequest       = "request"
	TypeDecision      = "decision"
	TypeAnswer        = "answer"
	TypeWorkspaceRed  = "workspace_red"
	TypeWorkspaceHeld = "workspace_held"
	TypeCheckinFailed = "checkin_failed"
	TypeMention       = "mention"
	TypeItemDone      = "item_done"
	TypeRuleFailed    = "rule_failed"
	TypeBrief         = "brief"
)

// Types are the types of notification, in the order settings list them.
var Types = []string{TypeRequest, TypeDecision, TypeAnswer, TypeWorkspaceRed, TypeWorkspaceHeld, TypeCheckinFailed, TypeMention,
	TypeItemDone, TypeRuleFailed, TypeBrief}

// commandTypes are the types the notify command runs for.
var commandTypes = []string{TypeWorkspaceRed, TypeWorkspaceHeld, TypeDecision}

// EventPrefix starts the type of a notification's stream event.
const EventPrefix = "notification."

// The targets and states of a delivery.
const (
	targetWebhook = "webhook"
	targetCommand = "command"
	statePending  = "pending"
)

// Event is what happened: Link is a path relative to the server's URL.
type Event struct {
	Type  string
	Title string
	Body  string
	Link  string
}

// Querier reads the database, in a transaction or not.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Notify records e in tx and tells each member of userIDs once: a
// notification, an event of type notification.<type> on the member's
// stream alone, with browser from their settings, and a webhook delivery
// when their webhook takes the type. A workspace turning red or held and a
// decision also get one delivery for the notify command, whoever is told.
// Times come from the context's clock.
func Notify(ctx context.Context, tx *sql.Tx, e Event, userIDs []string) error {
	now := clock.From(ctx)().UTC().Format(audit.TimeLayout)
	eventID := uuid.NewString()
	if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_notify_events (id, type, title, body, link, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, eventID, e.Type, e.Title, e.Body, e.Link, now); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, user := range userIDs {
		if seen[user] {
			continue
		}
		seen[user] = true
		if err := notifyOne(ctx, tx, e, eventID, user, now); err != nil {
			return err
		}
	}
	if slices.Contains(commandTypes, e.Type) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_deliveries (id, event_id, target, state, next_at)
			VALUES (?, ?, ?, ?, ?)`, uuid.NewString(), eventID, targetCommand, statePending, now); err != nil {
			return err
		}
	}
	return nil
}

// notifyOne tells the member of the event.
func notifyOne(ctx context.Context, tx *sql.Tx, e Event, eventID, user, now string) error {
	id := uuid.NewString()
	if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_notifications (id, event_id, user_id, created_at) VALUES (?, ?, ?, ?)`,
		id, eventID, user, now); err != nil {
		return err
	}
	st, err := load(ctx, tx, user)
	if err != nil {
		return err
	}
	data, err := json.Marshal(map[string]any{
		"id": id, "type": e.Type, "title": e.Title, "body": e.Body, "link": e.Link, "browser": st.browser(e.Type),
	})
	if err != nil {
		return err
	}
	if _, err := events.Publish(ctx, tx, events.Event{Type: EventPrefix + e.Type, OwnerID: user, Data: data}); err != nil {
		return err
	}
	if st.WebhookURL != "" && slices.Contains(st.WebhookTypes, e.Type) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_deliveries (id, notification_id, target, state, next_at)
			VALUES (?, ?, ?, ?, ?)`, uuid.NewString(), id, targetWebhook, statePending, now); err != nil {
			return err
		}
	}
	return nil
}

// Members are the user ids of the team's members.
func Members(ctx context.Context, q Querier) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT m.user_id FROM org_members m JOIN outpost_team t ON t.org_id = m.org_id
		ORDER BY m.user_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func init() {
	// A notification is its member's alone, and needs tasks:read: most
	// carry a task's or a decision's text, and none is sent without it.
	events.RequireTasksRead(EventPrefix)
	events.RegisterVisibility(EventPrefix, func(_ context.Context, _ *apikit.DB, userID string, e events.Event) bool {
		return e.OwnerID != "" && e.OwnerID == userID
	})
}

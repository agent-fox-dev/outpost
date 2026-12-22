// Package mentions brings members into a task with an @mention: a
// message, note or comment that names @<username> of a member with a role
// on the task gives that member an entry in their inbox's mentions and a
// notification; one with no role first asks the task's owner to grant the
// member watch access.
package mentions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/notify"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// The states of a task's mention.
const (
	StateDelivered    = "delivered"
	StatePendingGrant = "pending_grant"
	StateRefused      = "refused"
)

// Section is the inbox section of a member's mentions.
const Section = "mentions"

// grantSource begins the source of a request to grant a mentioned member
// watch access: "mention_grant:<task mention id>".
const grantSource = "mention_grant"

// MsgNotFound answers a mention that is not the caller's.
const MsgNotFound = "mention not found"

// excerptSpan is how many code points of the text an excerpt keeps on
// either side of the mention.
const excerptSpan = 100

// pattern finds a mention: @<username> not preceded by a letter, digit,
// '_', '.' or '@'.
var pattern = regexp.MustCompile(`(^|[^A-Za-z0-9_.@])@([a-z0-9][a-z0-9_-]*)`)

// Found is a member a text mentions, at its first mention.
type Found struct {
	Username string
	Excerpt  string
}

// Find answers the usernames text mentions, each once, at its first
// mention, with the excerpt around it: excerptSpan code points before the
// '@' and after the mention's end, '…' where the text was cut.
func Find(text string) []Found {
	var out []Found
	seen := map[string]bool{}
	for _, m := range pattern.FindAllStringSubmatchIndex(text, -1) {
		name := text[m[4]:m[5]]
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, Found{Username: name, Excerpt: excerpt(text, m[4]-1, m[5])})
	}
	return out
}

// excerpt is text from excerptSpan code points before byte at to
// excerptSpan after byte end, with '…' at each cut.
func excerpt(text string, at, end int) string {
	start := at
	for i := 0; i < excerptSpan && start > 0; i++ {
		_, size := utf8.DecodeLastRuneInString(text[:start])
		start -= size
	}
	stop := end
	for i := 0; i < excerptSpan && stop < len(text); i++ {
		_, size := utf8.DecodeRuneInString(text[stop:])
		stop += size
	}
	out := text[start:stop]
	if start > 0 {
		out = "…" + out
	}
	if stop < len(text) {
		out += "…"
	}
	return out
}

// Handlers serves the members' removal of their mentions.
type Handlers struct {
	DB     *apikit.DB
	TeamID string
}

// Register mounts DELETE /me/mentions/:id on the API group, beside
// GET /me/inbox: a member, a person, with the scope tasks:read.
func (h *Handlers) Register(api *echo.Group) {
	api.DELETE("/me/mentions/:id", h.remove, team.RequireMember(h.DB.SqlDB, h.TeamID), team.RequirePerson)
}

// remove serves DELETE /me/mentions/:id: the caller's inbox entry goes;
// the task's history keeps the mention.
func (h *Handlers) remove(c echo.Context) error {
	if err := apikit.RequirePermission(c, "tasks", "read"); err != nil {
		return err
	}
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	res, err := h.DB.SqlDB.ExecContext(c.Request().Context(), `DELETE FROM outpost_mentions WHERE id = ? AND user_id = ?`, c.Param("id"), me)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return echo.NewHTTPError(http.StatusNotFound, MsgNotFound)
	}
	return c.NoContent(http.StatusNoContent)
}

// Entry is an entry of a member's mentions.
type Entry struct {
	ID         string        `json:"id"`
	TaskNumber int64         `json:"task_number"`
	By         tasks.UserRef `json:"by"`
	Kind       string        `json:"kind"`
	Excerpt    string        `json:"excerpt"`
	CreatedAt  string        `json:"created_at"`
}

// section is the inbox section of the member's mentions, oldest first.
func section(ctx context.Context, userID string) (any, error) {
	db := tasks.DB(ctx)
	if db == nil {
		return []Entry{}, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT m.id, tm.task_number, tm.by_id, COALESCE(u.username, ''), tm.kind, tm.excerpt, tm.created_at
		FROM outpost_mentions m JOIN outpost_task_mentions tm ON tm.id = m.task_mention_id
		LEFT JOIN users u ON u.id = tm.by_id
		WHERE m.user_id = ? ORDER BY tm.created_at, m.rowid`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.TaskNumber, &e.By.ID, &e.By.Username, &e.Kind, &e.Excerpt, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// onText finds the members a person's text to task n mentions: each with a
// role on the task is given the mention; for each without one the owner
// is asked to grant watch access.
func onText(ctx context.Context, tx *sql.Tx, n int64, authorID, kind, text string) error {
	found := Find(text)
	if len(found) == 0 {
		return nil
	}
	var owner string
	if err := tx.QueryRowContext(ctx, `SELECT owner_id FROM outpost_tasks WHERE number = ?`, n).Scan(&owner); err != nil {
		return err
	}
	now := clock.From(ctx)().UTC().Format(audit.TimeLayout)
	for _, f := range found {
		var userID string
		err := tx.QueryRowContext(ctx, `SELECT u.id FROM users u JOIN org_members m ON m.user_id = u.id WHERE u.username = ?`, f.Username).Scan(&userID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		role, err := tasks.Role(ctx, tx, n, userID)
		if err != nil {
			return err
		}
		id, state := uuid.NewString(), StateDelivered
		if role == tasks.RoleNone {
			state = StatePendingGrant
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_task_mentions (id, task_number, user_id, by_id, kind, excerpt, state, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, n, userID, authorID, kind, f.Excerpt, state, now); err != nil {
			return err
		}
		if state == StateDelivered {
			if err := deliver(ctx, tx, id); err != nil {
				return err
			}
			continue
		}
		if _, err := asks.CreateRequest(ctx, tx, asks.RequestSpec{
			TaskNumber: n, Kind: asks.KindConfirm, To: owner,
			Question: fmt.Sprintf("Grant %s watch access to task %d?", f.Username, n),
			Source:   grantSource + ":" + id,
		}); err != nil {
			return err
		}
	}
	return nil
}

// deliver gives the member the task's mention id in tx: the inbox entry,
// the entry of the task's thread and the notification.
func deliver(ctx context.Context, tx *sql.Tx, id string) error {
	var n int64
	var userID, by, excerpt string
	if err := tx.QueryRowContext(ctx, `SELECT tm.task_number, tm.user_id, COALESCE(u.username, ''), tm.excerpt
		FROM outpost_task_mentions tm LEFT JOIN users u ON u.id = tm.by_id WHERE tm.id = ?`, id).Scan(&n, &userID, &by, &excerpt); err != nil {
		return err
	}
	now := clock.From(ctx)().UTC().Format(audit.TimeLayout)
	if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_mentions (id, user_id, task_mention_id, created_at) VALUES (?, ?, ?, ?)`,
		uuid.NewString(), userID, id, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_task_thread (task_number, type, ref_id, created_at) VALUES (?, ?, ?, ?)`,
		n, tasks.ThreadMention, id, now); err != nil {
		return err
	}
	return notify.Notify(ctx, tx, notify.Event{
		Type: notify.TypeMention, Title: fmt.Sprintf("%s mentioned you on task %d", by, n),
		Body: excerpt, Link: fmt.Sprintf("/tasks/%d", n),
	}, []string{userID})
}

// answer takes the owner's answer to a request to grant a mentioned member
// watch access: yes grants watcher and delivers the mention, no refuses
// it. The agent is sent nothing.
func answer(ctx context.Context, db *sql.DB, a asks.Ask, answererID, ans string) error {
	_, id, _ := strings.Cut(a.Source, ":")
	return events.WithTx(ctx, db, func(tx *sql.Tx) error {
		var n int64
		var userID, state string
		if err := tx.QueryRowContext(ctx, `SELECT task_number, user_id, state FROM outpost_task_mentions WHERE id = ?`, id).
			Scan(&n, &userID, &state); err != nil {
			return err
		}
		if state != StatePendingGrant {
			return nil
		}
		if ans != "yes" {
			_, err := tx.ExecContext(ctx, `UPDATE outpost_task_mentions SET state = ? WHERE id = ?`, StateRefused, id)
			return err
		}
		if err := tasks.GrantWatch(ctx, tx, n, userID, audit.Actor{Kind: audit.ActorMember, ID: answererID}); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_task_mentions SET state = ? WHERE id = ?`, StateDelivered, id); err != nil {
			return err
		}
		return deliver(ctx, tx, id)
	})
}

func init() {
	tasks.OnText(onText)
	asks.RegisterAnswerHandler(grantSource, answer)
	// A yes grants access, which only the owner changes.
	asks.AddresseeOnly(grantSource)
	if _, err := asks.RegisterInboxSection(Section, section); err != nil {
		panic(err)
	}
}

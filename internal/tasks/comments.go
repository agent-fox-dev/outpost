package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// The refusals of a comment.
const (
	MsgBadLine        = "line must be at least 1"
	MsgNoPath         = "path is required"
	MsgBadCommentText = "comment must be 1 to 10000 characters"
)

// maxCommentText is the longest comment, in Unicode code points.
const maxCommentText = 10000

// Comment is a comment on a line of a task's diff.
type Comment struct {
	ID        string  `json:"id"`
	Path      string  `json:"path"`
	Line      int64   `json:"line"`
	Text      string  `json:"text"`
	Author    UserRef `json:"author"`
	CreatedAt string  `json:"created_at"`
}

// readComment checks a comment's body: a path, a line of at least 1 and a
// text of 1 to maxCommentText code points.
func readComment(fields map[string]json.RawMessage) (path string, line int64, body string, err error) {
	path, _, ok := text(fields, "path")
	if !ok || path == "" {
		return "", 0, "", bad(MsgNoPath)
	}
	if raw, found := fields["line"]; !found || json.Unmarshal(raw, &line) != nil || line < 1 {
		return "", 0, "", bad(MsgBadLine)
	}
	body, _, ok = text(fields, "text")
	if n := utf8.RuneCountInString(body); !ok || n < 1 || n > maxCommentText {
		return "", 0, "", bad(MsgBadCommentText)
	}
	return path, line, body, nil
}

// postComment serves POST /tasks/:n/comments {path, line, text}: the
// owner's or a Driver's comment on a line of the diff, sent at once to
// the agent as a message by its author ("Review comment on <path>:<line>:
// <text>"), queued behind a running turn, then stored.
func (h *Handlers) postComment(c echo.Context) error {
	t, err := h.at(c, RoleDriver)
	if err != nil {
		return err
	}
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	fields, err := team.ReadObject(c)
	if err != nil {
		return err
	}
	path, line, body, err := readComment(fields)
	if err != nil {
		return err
	}
	if t.archivedAt.Valid {
		return echo.NewHTTPError(http.StatusConflict, MsgArchived)
	}
	if err := h.driverAccount(c, t, me); err != nil {
		return err
	}
	ctx := c.Request().Context()
	msg := fmt.Sprintf("Review comment on %s:%d: %s", path, line, body)
	switch err := h.Runner.Send(ctx, t.number, me, msg, "a comment"); {
	case errors.Is(err, errArchived):
		return echo.NewHTTPError(http.StatusConflict, MsgArchived)
	case err != nil:
		return err
	}
	cm := Comment{ID: uuid.NewString(), Path: path, Line: line, Text: body, Author: UserRef{ID: me}, CreatedAt: h.Runner.stamp()}
	_ = h.DB.SqlDB.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, me).Scan(&cm.Author.Username)
	err = h.Runner.write(func() error {
		return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO outpost_task_comments (id, task_number, author_id, path, line, text, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				cm.ID, t.number, me, path, line, body, cm.CreatedAt); err != nil {
				return err
			}
			if err := addThread(ctx, tx, t.number, ThreadComment, cm.ID, cm.CreatedAt); err != nil {
				return err
			}
			return textWritten(ctx, tx, t.number, me, TextComment, body)
		})
	})
	if err != nil {
		return err
	}
	return c.JSON(http.StatusCreated, cm)
}

// ThreadEntry is an entry of a task's thread: a note (with its state), a
// comment (with its path and line) or a mention (with the member
// mentioned).
type ThreadEntry struct {
	Type      string   `json:"type"`
	ID        string   `json:"id"`
	Author    UserRef  `json:"author"`
	Text      string   `json:"text"`
	CreatedAt string   `json:"created_at"`
	Path      *string  `json:"path,omitempty"`
	Line      *int64   `json:"line,omitempty"`
	State     *string  `json:"state,omitempty"`
	Mentioned *UserRef `json:"mentioned,omitempty"`
}

// threadOf reads task n's thread, oldest first.
func threadOf(ctx context.Context, q Querier, n int64) ([]ThreadEntry, error) {
	rows, err := q.QueryContext(ctx, `SELECT th.type, th.ref_id, th.created_at,
		COALESCE(n.author_id, c.author_id, m.by_id, ''), COALESCE(u.username, ''), COALESCE(n.text, c.text, m.excerpt, ''),
		n.state, c.path, c.line, m.user_id, mu.username
		FROM outpost_task_thread th
		LEFT JOIN outpost_notes n ON th.type = 'note' AND n.id = th.ref_id
		LEFT JOIN outpost_task_comments c ON th.type = 'comment' AND c.id = th.ref_id
		LEFT JOIN outpost_task_mentions m ON th.type = 'mention' AND m.id = th.ref_id
		LEFT JOIN users u ON u.id = COALESCE(n.author_id, c.author_id, m.by_id)
		LEFT JOIN users mu ON mu.id = m.user_id
		WHERE th.task_number = ? ORDER BY th.id`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ThreadEntry{}
	for rows.Next() {
		var e ThreadEntry
		var state, path, mentionedID, mentioned sql.NullString
		var line sql.NullInt64
		if err := rows.Scan(&e.Type, &e.ID, &e.CreatedAt, &e.Author.ID, &e.Author.Username, &e.Text, &state, &path, &line,
			&mentionedID, &mentioned); err != nil {
			return nil, err
		}
		switch e.Type {
		case ThreadNote:
			e.State = &state.String
		case ThreadComment:
			e.Path, e.Line = &path.String, &line.Int64
		case ThreadMention:
			e.Mentioned = &UserRef{ID: mentionedID.String, Username: mentioned.String}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// thread serves GET /tasks/:n/thread: the task's notes, comments and
// mentions, oldest first.
func (h *Handlers) thread(c echo.Context) error {
	t, err := h.at(c, RoleWatcher)
	if err != nil {
		return err
	}
	entries, err := threadOf(c.Request().Context(), h.DB.SqlDB, t.number)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]any{"entries": entries})
}

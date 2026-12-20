package tasks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// KindTurn is the transcript kind of the event that starts each turn: who
// started it and the account it runs on.
const KindTurn = "turn"

// MsgNoTurn is the refusal of a stop when no turn runs.
const MsgNoTurn = "no turn is running"

// stopWait is how long a stop waits for the stopped run to end.
const stopWait = 10 * time.Second

var errNoTurn = errors.New(MsgNoTurn)

// drivenBy is the member whose message starts a turn on their own account:
// the author of a message or a comment who is not the task's owner; ""
// for every other turn, which runs on the owner's.
func drivenBy(t *task, m Message) string {
	if (m.Source == SourceMessage || m.Source == SourceComment) && m.Author != t.ownerID && m.Author != AuthorOutpost {
		return m.Author
	}
	return ""
}

// turnAccount is the account the turn of message m runs on, and the member
// the turn is by ("" for none). A Driver's message or comment runs on the
// Driver's account for the task's agent, else a team key; with neither
// (the account removed since the message was sent) it runs on the owner's.
// Every other turn runs on the owner's account, by the author of a
// person's answer or the owner's message.
func (r *Runner) turnAccount(ctx context.Context, t *task, m Message) (storedAccount, string, error) {
	by := ""
	if m.Author != AuthorOutpost && (m.Source == SourceMessage || m.Source == SourceComment || m.Source == SourceAnswer) {
		by = m.Author
	}
	if driver := drivenBy(t, m); driver != "" {
		a, err := accounts.Resolve(ctx, r.db, driver, t.agent)
		switch {
		case err == nil:
			account, err := accountOf(ctx, r.db, a.ID)
			return account, by, err
		case !errors.Is(err, accounts.ErrNoAccount):
			return storedAccount{}, "", err
		}
	}
	account, err := accountOf(ctx, r.db, t.accountID)
	return account, by, err
}

// turnEvent appends the event that starts a turn: by the member (none
// for ""), on the account.
func (r *Runner) turnEvent(ctx context.Context, t *task, by string, account storedAccount) {
	var who any
	if by != "" {
		var username string
		_ = r.db.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, by).Scan(&username)
		who = map[string]any{"id": by, "username": username}
	}
	r.appendEvent(ctx, t, KindTurn, "", map[string]any{
		"by":      who,
		"account": map[string]any{"id": account.ID, "kind": account.Kind, "team": account.Team},
	})
}

// driverAccount refuses, with 409 and accounts.ErrNoAccount's message, a
// message or comment of a Driver who has no account for the task's agent
// and no team key to run its turn on. The owner's run on the task's own.
func (h *Handlers) driverAccount(c echo.Context, t *task, me string) error {
	if me == t.ownerID {
		return nil
	}
	_, err := accounts.Resolve(c.Request().Context(), h.DB.SqlDB, me, t.agent)
	if errors.Is(err, accounts.ErrNoAccount) {
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	}
	return err
}

// cancelLostDrivers cancels, in tx, the queued messages and comments of
// task n by members whose role on it is now below driver.
func cancelLostDrivers(ctx context.Context, tx *sql.Tx, n int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT m.id, m.author_id, t.owner_id FROM outpost_messages m
		JOIN outpost_tasks t ON t.id = m.task_id
		WHERE t.number = ? AND m.state = ? AND m.source IN (?, ?) AND m.author_id <> t.owner_id`,
		n, MessageQueued, SourceMessage, SourceComment)
	if err != nil {
		return err
	}
	type queued struct{ id, author, owner string }
	var all []queued
	for rows.Next() {
		var q queued
		if err := rows.Scan(&q.id, &q.author, &q.owner); err != nil {
			rows.Close()
			return err
		}
		all = append(all, q)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	roles := map[string]MemberRole{}
	for _, q := range all {
		role, seen := roles[q.author]
		if !seen {
			if role, err = Role(ctx, tx, n, q.author); err != nil {
				return err
			}
			roles[q.author] = role
		}
		if role >= RoleDriver {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_messages SET state = ? WHERE id = ? AND state = ?`,
			MessageCancelled, q.id, MessageQueued); err != nil {
			return err
		}
		if err := publishMessage(ctx, tx, n, q.owner, q.id, MessageCancelled); err != nil {
			return err
		}
	}
	return nil
}

// stop serves POST /tasks/:n/stop: the owner or a Driver ends the running
// turn; queued messages wait for the next message sent.
func (h *Handlers) stop(c echo.Context) error {
	t, _, err := h.taskAt(c, RoleDriver)
	if err != nil {
		return err
	}
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	var username string
	_ = h.DB.SqlDB.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, me).Scan(&username)
	switch err := h.Runner.Stop(ctx, t.number, username); {
	case errors.Is(err, errNoTurn):
		return echo.NewHTTPError(http.StatusConflict, MsgNoTurn)
	case err != nil:
		return err
	}
	if t, err = loadTask(ctx, h.DB.SqlDB, t.number); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, h.viewFor(c, t))
}

// Stop ends the running turn of task n as a stop the runner expects, once
// its run has ended (within stopWait), leaves the task idle with the
// notice "stopped by <by>", and delivers nothing: its queued messages wait
// for the next message sent. A task with no turn running answers
// errNoTurn.
func (r *Runner) Stop(ctx context.Context, n int64, by string) error {
	ctx = context.WithoutCancel(ctx)
	unlock := r.lock(n)
	t, err := loadTask(ctx, r.db, n)
	if err == nil && t.state != StateWorking {
		err = errNoTurn
	}
	if err != nil {
		unlock()
		return err
	}
	ar := r.currentRun(n)
	r.setTurn(n, Message{})
	r.stopAgent(n)
	unlock()
	if ar != nil {
		ended := make(chan struct{})
		go func() {
			_ = ar.run.Wait()
			close(ended)
		}()
		select {
		case <-ended:
		case <-time.After(stopWait):
			r.log.Warn("a stopped agent did not end", "task", n)
		}
	}
	unlock = r.lock(n)
	defer unlock()
	if _, err := r.moveState(ctx, n, StateIdle, "", StateWorking); err != nil {
		return err
	}
	r.notice(ctx, t, fmt.Sprintf("stopped by %s", by))
	return nil
}


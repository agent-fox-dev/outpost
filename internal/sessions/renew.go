package sessions

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/engine"
)

// RenewEvery is how often the running sessions' tokens are checked.
const RenewEvery = 10 * time.Minute

// RenewBefore is how long before its expiry a session's newest token is
// renewed.
const RenewBefore = 2 * time.Hour

// running is the condition of a task whose session runs.
const running = `state IN ('starting', 'idle', 'working') AND archived_at IS NULL AND container_id IS NOT NULL AND container_id != ''`

// Renew issues a new token for every running session whose newest token
// has less than RenewBefore left, writes it to the session's token file
// and keeps the old token, which stays valid until its own expiry. A
// session that ended meanwhile is left alone: the check runs under the
// task's lock, which its revocation takes too.
func Renew(ctx context.Context, db *apikit.DB, eng engine.Engine, now time.Time) error {
	rows, err := db.SqlDB.QueryContext(ctx, `SELECT number FROM outpost_tasks WHERE `+running)
	if err != nil {
		return err
	}
	var numbers []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		numbers = append(numbers, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	for _, n := range numbers {
		errs = append(errs, renew(ctx, db.SqlDB, eng, n, now))
	}
	return errors.Join(errs...)
}

func renew(ctx context.Context, db *sql.DB, eng engine.Engine, n int64, now time.Time) error {
	defer lock(n)()
	var owner, container string
	err := db.QueryRowContext(ctx, `SELECT owner_id, container_id FROM outpost_tasks WHERE number = ? AND `+running, n).
		Scan(&owner, &container)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var newest sql.NullString
	if err := db.QueryRowContext(ctx,
		`SELECT MAX(expires_at) FROM outpost_session_tokens WHERE task_number = ? AND revoked_at IS NULL`, n).Scan(&newest); err != nil {
		return err
	}
	if !newest.Valid {
		return nil
	}
	exp, err := time.Parse(TimeLayout, newest.String)
	if err != nil {
		return err
	}
	if exp.Sub(now) >= RenewBefore {
		return nil
	}
	tok, err := issue(ctx, db, owner, n, now)
	if err != nil {
		return err
	}
	if err := WriteToken(ctx, eng, container, tok); err != nil {
		// A token the agent never got must not stop the next pass from
		// renewing.
		if rerr := revokeToken(ctx, db, tok, now); rerr != nil {
			return errors.Join(err, rerr)
		}
		return err
	}
	return nil
}

// StartRenewer runs Renew every interval until the returned stop is called.
func StartRenewer(ctx context.Context, db *apikit.DB, eng engine.Engine, every time.Duration, now func() time.Time) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := Renew(ctx, db, eng, now()); err != nil && ctx.Err() == nil {
					slog.Warn("renewing the session tokens", "error", err)
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

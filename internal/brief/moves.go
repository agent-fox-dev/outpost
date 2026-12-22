package brief

import (
	"context"
	"log/slog"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

func init() {
	items.OnState(moved)
}

// moved records a move of item n from a goroutine: the callback runs
// inside the moving transaction, and the goroutine's own write waits for
// it to commit. A move with no database in its context (no runner) is
// not recorded.
func moved(ctx context.Context, n int64, from, to, event string) {
	db := tasks.DB(ctx)
	if db == nil {
		return
	}
	at := clock.From(ctx)().UTC().Format(audit.TimeLayout)
	go func() {
		if _, err := db.ExecContext(context.WithoutCancel(ctx), `INSERT INTO outpost_item_moves (item_number, from_state,
			to_state, event, at) VALUES (?, ?, ?, ?, ?)`, n, from, to, event, at); err != nil {
			slog.Warn("brief: recording an item's move", "item", n, "error", err)
		}
	}()
}

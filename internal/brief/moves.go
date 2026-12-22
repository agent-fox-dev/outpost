package brief

import (
	"context"
	"database/sql"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/items"
)

func init() {
	items.OnStateTx(moved)
}

// moved records a move of item n in the moving transaction, so that a
// move rolled back leaves no record.
func moved(ctx context.Context, tx *sql.Tx, n int64, from, to, event string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO outpost_item_moves (item_number, from_state, to_state, event, at)
		VALUES (?, ?, ?, ?, ?)`, n, from, to, event, clock.From(ctx)().UTC().Format(audit.TimeLayout))
	return err
}

package items

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// verifying selects the verifying items the landing pass checks: those
// with no repair item under way, whose repair decides them, and no revert
// due.
const verifying = `state = 'verifying' AND revert_due = 0 AND NOT EXISTS (SELECT 1 FROM outpost_items r
	WHERE r.repair_of = outpost_items.number AND r.state NOT IN ('done', 'abandoned'))`

// verifyWorkspace runs the health command on the landed commit of each
// verifying item of the workspace, in landing order.
func (h *Handlers) verifyWorkspace(ctx context.Context, wsID string) error {
	rows, err := h.DB.SqlDB.QueryContext(ctx, `SELECT number FROM outpost_items WHERE workspace_id = ? AND `+verifying+` `+landingOrder, wsID)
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
	if err := rows.Err(); err != nil || len(numbers) == 0 {
		return err
	}
	ws, err := workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, wsID)
	if err != nil {
		return err
	}
	hb, err := h.OpenHub(ws.Spec)
	if err != nil {
		return err
	}
	for _, n := range numbers {
		if err := h.verify(ctx, ws, hb, n); err != nil {
			return err
		}
	}
	return nil
}

// verify runs the health command on item n's landed commit: when it
// passes the item moves on to publishing and the commit is the
// workspace's healthy head; when it fails the workspace turns red with
// the reason and a repair item is made, planned ahead of every other. A
// repair item's verification settles the repair (repaired).
// An engine or hub that does not answer records nothing: the next tick
// tries again.
func (h *Handlers) verify(ctx context.Context, ws workspaces.Session, hb hub.Hub, n int64) error {
	it, err := Load(ctx, h.DB.SqlDB, n)
	if err != nil {
		return err
	}
	ok, reason, err := workspaces.RunHealth(ctx, h.engine(), hb, ws, it.LandedSHA)
	if err != nil {
		return fmt.Errorf("running the health command on %s: %w", short(it.LandedSHA), err)
	}
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if live, err := live(ctx, tx, n); err != nil || !live {
			return err
		}
		if now, err := Load(ctx, tx, n); err != nil || now.State != StateVerifying {
			return err
		}
		switch {
		case it.RepairOf != 0:
			return h.repaired(ctx, tx, ws, it, ok, reason)
		case ok:
			return healthy(ctx, tx, ws.ID, it)
		}
		return h.broken(ctx, tx, ws, it, reason)
	})
	if err == nil {
		h.Wake()
	}
	return err
}

// healthy moves the verifying item on to publishing in tx, its landed
// commit the workspace's healthy head.
func healthy(ctx context.Context, tx *sql.Tx, wsID string, it Item) error {
	if err := Move(ctx, tx, it.Number, EventHealthy); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE outpost_workspaces SET healthy_sha = ? WHERE id = ?`, it.LandedSHA, wsID)
	return err
}

// healthFailed is the reason of a red workspace whose health command
// failed on the commit.
func healthFailed(sha, reason string) string {
	return fmt.Sprintf("health failed on %s: %s", short(sha), reason)
}

// broken turns the workspace red in tx, the health command having failed
// on the item's landed commit for the reason, and makes the repair item:
// a defect of the item's owner, planned without a plan decision, whose
// text is the output and the landed change.
func (h *Handlers) broken(ctx context.Context, tx *sql.Tx, ws workspaces.Session, it Item, reason string) error {
	if err := workspaces.SetState(ctx, tx, ws.ID, workspaces.StateRed, healthFailed(it.LandedSHA, reason)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET health_output = ? WHERE number = ?`, reason, it.Number); err != nil {
		return err
	}
	change := ""
	if it.Change != nil {
		change = " (change " + changeLine(it.Change) + ")"
	}
	text := fmt.Sprintf("The health command failed on %s of %s after item %d%s landed there:\n\n%s\n\n"+
		"Make the health command pass on %s again.", it.LandedSHA, ws.DefaultBranch, it.Number, change, reason, ws.DefaultBranch)
	repair, err := insert(ctx, tx, newItem{
		workspace: ws.ID, kind: "defect", title: fmt.Sprintf("Repair main after item %d", it.Number), text: text,
		plan: true, state: StateNew,
	}, it.OwnerID, fmt.Sprintf("made by Outpost to repair %s after item %d landed", ws.DefaultBranch, it.Number))
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET repair_of = ? WHERE number = ?`, it.Number, repair); err != nil {
		return err
	}
	return addNotice(ctx, tx, it.Number, fmt.Sprintf("the health command failed on %s; item %d repairs it", short(it.LandedSHA), repair))
}

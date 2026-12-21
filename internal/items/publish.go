package items

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/notify"
	"github.com/agent-fox-dev/outpost/internal/team"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// SectionDone is the inbox section of the member's finished items.
const SectionDone = "done"

// maxSyncFailures is how many failed syncs in a row raise origin.
const maxSyncFailures = 3

func init() {
	if _, err := asks.RegisterInboxSection(SectionDone, doneSection); err != nil {
		panic(err)
	}
}

// publishing selects the publishing items that wait on no origin
// decision.
const publishing = `state = 'publishing' AND NOT EXISTS (SELECT 1 FROM outpost_asks a WHERE a.type = 'decision'
	AND a.kind = 'origin' AND a.item_ref = CAST(outpost_items.number AS TEXT) AND a.state = 'open')`

// publishWorkspace publishes each publishing item of the workspace, in
// landing order, that waits on no origin decision.
func (h *Handlers) publishWorkspace(ctx context.Context, wsID string) error {
	numbers, err := numbersOf(ctx, h.DB.SqlDB, `SELECT number FROM outpost_items WHERE workspace_id = ? AND `+publishing+` `+landingOrder, wsID)
	if err != nil || len(numbers) == 0 {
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
		if err := h.publish(ctx, ws, hb, n); err != nil {
			return err
		}
	}
	return nil
}

// publish syncs the default branch, then pushes it to origin where the
// hub keeps a copy, and finishes item n. A diverged origin, a refused
// push or the third failed sync in a row asks every Admin origin, and
// the item stays publishing until the answer.
func (h *Handlers) publish(ctx context.Context, ws workspaces.Session, hb hub.Hub, n int64) error {
	sync, err := hb.Sync(ctx, ws.DefaultBranch)
	if err != nil {
		return h.syncFailed(ctx, ws.ID, n, err)
	}
	if err := h.syncWorked(ctx, ws.ID); err != nil {
		return err
	}
	switch {
	case sync.Default == hub.SyncDiverged:
		return h.askOrigin(ctx, ws.ID, n, "origin has diverged from "+ws.DefaultBranch)
	case !slices.Contains(syncKept, sync.Default):
		return h.askOrigin(ctx, ws.ID, n, "the sync of "+ws.DefaultBranch+" answered "+sync.Default)
	}
	if _, err := hb.PushDefault(ctx, ws.DefaultBranch); err != nil {
		return h.askOrigin(ctx, ws.ID, n, "the push of "+ws.DefaultBranch+" was refused: "+err.Error())
	}
	return h.finish(ctx, n)
}

// syncWorked restarts the workspace's count of failed syncs.
func (h *Handlers) syncWorked(ctx context.Context, wsID string) error {
	_, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_workspaces SET sync_failures = 0 WHERE id = ? AND sync_failures <> 0`, wsID)
	return err
}

// syncFailed counts a failed sync of the workspace for item n; the third
// in a row, and every one after it until a sync works, asks origin. It
// answers the failure.
func (h *Handlers) syncFailed(ctx context.Context, wsID string, n int64, failure error) error {
	var failures int
	err := events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_workspaces SET sync_failures = sync_failures + 1 WHERE id = ?`, wsID); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT sync_failures FROM outpost_workspaces WHERE id = ?`, wsID).Scan(&failures); err != nil {
			return err
		}
		if failures < maxSyncFailures {
			return nil
		}
		return askOriginIn(ctx, tx, wsID, n, fmt.Sprintf("the sync failed %d times in a row: %v", failures, failure))
	})
	if err != nil {
		return err
	}
	return fmt.Errorf("syncing the default branch: %w", failure)
}

// askOrigin asks every Admin origin about item n, for the reason.
func (h *Handlers) askOrigin(ctx context.Context, wsID string, n int64, reason string) error {
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error { return askOriginIn(ctx, tx, wsID, n, reason) })
}

// askOriginIn asks every Admin origin in tx about item n of the
// workspace, for the reason, unless one is open already: retry tries
// again.
func askOriginIn(ctx context.Context, tx *sql.Tx, wsID string, n int64, reason string) error {
	var open int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM outpost_asks WHERE type = 'decision' AND kind = ? AND item_ref = ?
		AND state = 'open'`, kindOrigin, Ref(n)).Scan(&open); err != nil || open > 0 {
		return err
	}
	w, err := readLandingWorkspace(ctx, tx, wsID)
	if err != nil {
		return err
	}
	it, err := Load(ctx, tx, n)
	if err != nil {
		return err
	}
	return AskAdmins(ctx, tx, kindOrigin, Ref(n), fmt.Sprintf("Item %d cannot reach origin of %s", n, w.name),
		fmt.Sprintf("Item %d of workspace %s is %s, and origin stops it: %s.\n\nRetry tries again.", n, w.name, it.State, reason), nil)
}

// finish sets the publishing item n done, adds the entry of its change,
// its commit and the tokens its sessions spent to its owner's section
// done, and notifies the owner with type item_done.
func (h *Handlers) finish(ctx context.Context, n int64) error {
	err := events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		it, err := Load(ctx, tx, n)
		if err != nil || it.State != StatePublishing {
			return err
		}
		if err := Move(ctx, tx, n, EventPublished); err != nil {
			return err
		}
		var tokens int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(input_tokens + output_tokens), 0) FROM outpost_item_sessions
			WHERE item_number = ?`, n).Scan(&tokens); err != nil {
			return err
		}
		var change any
		var parts []string
		if it.Change != nil {
			change = jsonColumn(doneChange{Number: it.Change.Number, URL: it.Change.URL})
			parts = append(parts, fmt.Sprintf("change %d", it.Change.Number))
		}
		parts = append(parts, "commit "+short(it.LandedSHA), fmt.Sprintf("%d tokens", tokens))
		if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_done_entries (id, user_id, item_number, change, commit_sha, tokens, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, uuid.NewString(), it.OwnerID, n, change, it.LandedSHA, tokens, format(clock.From(ctx)())); err != nil {
			return err
		}
		if err := notify.Notify(ctx, tx, notify.Event{Type: notify.TypeItemDone, Title: fmt.Sprintf("Item %d is done", n),
			Body: strings.Join(parts, ", "), Link: fmt.Sprintf("/items/%d", n)}, []string{it.OwnerID}); err != nil {
			return err
		}
		return addNotice(ctx, tx, n, "done: "+strings.Join(parts, ", "))
	})
	if err == nil {
		h.Wake()
	}
	return err
}

// doneChange is the change of a done entry.
type doneChange struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
}

// DoneEntry is an entry of a member's section done.
type DoneEntry struct {
	ID         string      `json:"id"`
	ItemNumber int64       `json:"item_number"`
	Change     *doneChange `json:"change"`
	Commit     string      `json:"commit"`
	Tokens     int64       `json:"tokens"`
	CreatedAt  string      `json:"created_at"`
}

// doneSection is the inbox section done of the member: their finished
// items' entries, oldest first.
func doneSection(ctx context.Context, userID string) (any, error) {
	h := handlersOf(ctx)
	if h == nil {
		return []DoneEntry{}, nil
	}
	rows, err := h.DB.SqlDB.QueryContext(ctx, `SELECT id, item_number, change, commit_sha, tokens, created_at
		FROM outpost_done_entries WHERE user_id = ? ORDER BY created_at, rowid`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DoneEntry{}
	for rows.Next() {
		var e DoneEntry
		var change sql.NullString
		if err := rows.Scan(&e.ID, &e.ItemNumber, &change, &e.Commit, &e.Tokens, &e.CreatedAt); err != nil {
			return nil, err
		}
		if change.Valid {
			e.Change = &doneChange{}
			if err := json.Unmarshal([]byte(change.String), e.Change); err != nil {
				return nil, err
			}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// msgDoneNotFound answers the removal of an entry the caller does not have.
const msgDoneNotFound = "entry not found"

// registerDone mounts DELETE /me/done/:id on the API group, beside GET
// /me/inbox: a member, a person, with the scope items:read.
func (h *Handlers) registerDone(api *echo.Group) {
	api.DELETE("/me/done/:id", h.read(h.removeDone), team.RequireMember(h.DB.SqlDB, h.TeamID), team.RequirePerson)
}

// removeDone serves DELETE /me/done/:id: the caller's entry goes; the
// item keeps its history.
func (h *Handlers) removeDone(c echo.Context) error {
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	res, err := h.DB.SqlDB.ExecContext(c.Request().Context(), `DELETE FROM outpost_done_entries WHERE id = ? AND user_id = ?`, c.Param("id"), me)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return echo.NewHTTPError(http.StatusNotFound, msgDoneNotFound)
	}
	return c.NoContent(http.StatusNoContent)
}

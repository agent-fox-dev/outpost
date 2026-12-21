package items

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// SourceHealth is the source of the finding a reverted item's rework
// answers: the health command's failure its landing caused.
const SourceHealth = "health"

// msgBrokeMain is the text of that finding, whose output is the failure.
const msgBrokeMain = "the landing broke main"

// repaired settles a repair item's verification in tx: when its health
// passed the workspace turns green at its landed commit and the item it
// repairs moves on to publishing with it; when it failed the repair is
// abandoned, which makes the repaired item's landing due to be reverted,
// and the workspace stays red for the reason.
func (h *Handlers) repaired(ctx context.Context, tx *sql.Tx, ws workspaces.Session, it Item, ok bool, reason string) error {
	if !ok {
		if err := workspaces.SetState(ctx, tx, ws.ID, workspaces.StateRed, healthFailed(it.LandedSHA, reason)); err != nil {
			return err
		}
		if err := Move(ctx, tx, it.Number, EventAbandon); err != nil {
			return err
		}
		if err := asks.CancelForItem(ctx, tx, Ref(it.Number)); err != nil {
			return err
		}
		return addNotice(ctx, tx, it.Number, fmt.Sprintf("the health command failed on %s after the repair landed; "+
			"the repair is abandoned and the landing of item %d is reverted", short(it.LandedSHA), it.RepairOf))
	}
	if err := healthy(ctx, tx, ws.ID, it); err != nil {
		return err
	}
	if err := workspaces.SetState(ctx, tx, ws.ID, workspaces.StateGreen, ""); err != nil {
		return err
	}
	of, err := Load(ctx, tx, it.RepairOf)
	if err != nil || of.State != StateVerifying {
		return err
	}
	if err := Move(ctx, tx, of.Number, EventHealthy); err != nil {
		return err
	}
	return addNotice(ctx, tx, of.Number, fmt.Sprintf("item %d repaired %s; the health command passes on %s",
		it.Number, ws.DefaultBranch, short(it.LandedSHA)))
}

// revertWorkspace reverts the landing of each item of the workspace whose
// revert is due.
func (h *Handlers) revertWorkspace(ctx context.Context, wsID string) error {
	numbers, err := numbersOf(ctx, h.DB.SqlDB, `SELECT number FROM outpost_items WHERE workspace_id = ? AND revert_due = 1
		ORDER BY number`, wsID)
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
		if err := h.revertLanding(ctx, ws, hb, n); err != nil {
			return err
		}
	}
	return nil
}

// numbersOf answers the item numbers the query selects.
func numbersOf(ctx context.Context, q Querier, query string, args ...any) ([]int64, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// revertLanding reverts item n's landing, the landings of its abandoned
// repairs first, the latest first, and returns the item to planning with
// a new plan decision whose body holds the health command's failure. The
// health command then runs on the default branch after the revert: when
// it passes the workspace is green; when it fails every Admin is asked
// main_red and the workspace stays red. The revert stays due until that
// run is recorded, so a revert recorded and cut short before it runs the
// health command at the next pass and reverts nothing again.
func (h *Handlers) revertLanding(ctx context.Context, ws workspaces.Session, hb hub.Hub, n int64) error {
	it, err := Load(ctx, h.DB.SqlDB, n)
	if err != nil {
		return err
	}
	var tip string
	if it.State == StateVerifying && it.RevertedAt == "" {
		if tip, err = h.undoLanding(ctx, ws, hb, it); err != nil {
			return err
		}
	} else {
		sync, err := hb.Sync(ctx, ws.DefaultBranch)
		if err != nil {
			return fmt.Errorf("syncing %s after the revert of item %d: %w", ws.DefaultBranch, n, err)
		}
		tip = sync.Tip
	}
	ok, reason, err := workspaces.RunHealth(ctx, h.engine(), hb, ws, tip)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		reason = "the health command could not run: " + err.Error()
	}
	rec := context.WithoutCancel(ctx)
	err = events.WithTx(rec, h.DB.SqlDB, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(rec, `UPDATE outpost_items SET revert_due = 0 WHERE number = ?`, n); err != nil {
			return err
		}
		if !ok {
			w, err := readLandingWorkspace(rec, tx, ws.ID)
			if err != nil {
				return err
			}
			return h.askMainRed(rec, tx, w, n, tip, reason)
		}
		if err := workspaces.SetState(rec, tx, ws.ID, workspaces.StateGreen, ""); err != nil {
			return err
		}
		_, err := tx.ExecContext(rec, `UPDATE outpost_workspaces SET healthy_sha = ? WHERE id = ?`, tip, ws.ID)
		return err
	})
	if err == nil && ok {
		h.Wake()
	}
	return err
}

// undoLanding reverts the landings of the verifying item's abandoned
// repairs, then its own, and records each as it is done, the item back to
// planning with a new plan decision; it answers the default branch's tip
// after the revert. A revert is recorded even when a stop comes
// meanwhile, so that it is never sent twice.
func (h *Handlers) undoLanding(ctx context.Context, ws workspaces.Session, hb hub.Hub, it Item) (string, error) {
	n := it.Number
	rec := context.WithoutCancel(ctx)
	repairs, err := numbersOf(ctx, h.DB.SqlDB, `SELECT number FROM outpost_items WHERE repair_of = ? AND state = ?
		AND landed_sha <> '' AND reverted_at IS NULL ORDER BY number DESC`, n, StateAbandoned)
	if err != nil {
		return "", err
	}
	for _, r := range repairs {
		rit, err := Load(ctx, h.DB.SqlDB, r)
		if err != nil {
			return "", err
		}
		revert, tip, err := h.undo(ctx, ws, hb, rit)
		if err != nil {
			return "", fmt.Errorf("reverting the landing of repair item %d: %w", r, err)
		}
		if err := events.WithTx(rec, h.DB.SqlDB, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(rec, `UPDATE outpost_items SET reverted_at = ?, revert_sha = ? WHERE number = ?`,
				format(clock.From(rec)()), revert, r); err != nil {
				return err
			}
			return addNotice(rec, tx, r, fmt.Sprintf("its landing was reverted; %s is at %s", ws.DefaultBranch, short(tip)))
		}); err != nil {
			return "", err
		}
	}
	revert, tip, err := h.undo(ctx, ws, hb, it)
	if err != nil {
		return "", fmt.Errorf("reverting the landing of item %d: %w", n, err)
	}
	var output string
	if err := h.DB.SqlDB.QueryRowContext(rec, `SELECT health_output FROM outpost_items WHERE number = ?`, n).Scan(&output); err != nil {
		return "", err
	}
	if err := events.WithTx(rec, h.DB.SqlDB, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(rec, `UPDATE outpost_items SET reverted_at = ?, revert_sha = ? WHERE number = ?`,
			format(clock.From(rec)()), revert, n); err != nil {
			return err
		}
		if err := Move(rec, tx, n, EventReverted); err != nil {
			return err
		}
		if _, err := decisions.Create(rec, tx, decisions.New{
			Kind: "plan", ItemRef: Ref(n), To: it.OwnerID,
			Title: cut(fmt.Sprintf("Plan for item %d after its landing was reverted: %s", n, it.Title), maxDecisionTitle),
			Body: fmt.Sprintf("The landing of item %d broke %s of workspace %s, and it was reverted. The health command failed:\n\n%s\n\n"+
				"Approve re-applies the change on %s and reworks it with this failure as its finding.",
				n, ws.DefaultBranch, ws.Name, output, ws.DefaultBranch),
		}); err != nil {
			return err
		}
		return addNotice(rec, tx, n, fmt.Sprintf("its landing was reverted; %s is at %s and the plan waits for its owner's decision",
			ws.DefaultBranch, short(tip)))
	}); err != nil {
		return "", err
	}
	h.Wake()
	return tip, nil
}

// revertScript clones the default branch $0 of $1, reverts the merge $2
// against its first parent as $4 <$5> and pushes the revert with the
// refspec $3, printing it.
const revertScript = `mkdir -p "$HOME" && rm -rf repo && git clone --quiet --branch "$0" -- "$1" repo && cd repo &&
git -c user.name="$4" -c user.email="$5" revert --no-edit -m 1 "$2" >/dev/null || exit 10
git push --quiet origin "$3" && git rev-parse HEAD`

// undo reverts the item's landing and lands the revert: on Parley the
// hub's revert change; on GitHub a revert commit Outpost makes on
// revert/<n> from the default branch, opened as a pull request and
// marked ready; on Git that commit pushed to the default branch. The
// three checks are reported passed on the revert before it lands. It
// answers the revert commit and the default branch's head after it.
func (h *Handlers) undo(ctx context.Context, ws workspaces.Session, hb hub.Hub, it Item) (string, string, error) {
	n := it.Number
	summary := fmt.Sprintf("revert of item %d", n)
	report := func(c hub.Check) error {
		for _, name := range hub.Checks {
			c.Name, c.Status, c.Summary = name, hub.CheckPassed, summary
			if err := hb.ReportCheck(ctx, c); err != nil {
				return fmt.Errorf("reporting %s on the revert: %w", name, err)
			}
		}
		return nil
	}
	if ws.Hub == hub.KindParley {
		if it.Change == nil {
			return "", "", fmt.Errorf("item %d has no change to revert", n)
		}
		c, err := hb.Revert(ctx, it.Change.Number)
		if err != nil {
			return "", "", err
		}
		if err := report(hub.Check{Change: c.Number, HubVersion: c.HubVersion, SHA: c.SHA}); err != nil {
			return "", "", err
		}
		landed, err := hb.Land(ctx, hub.Land{Change: c.Number, HubVersion: c.HubVersion, SHA: c.SHA})
		return c.SHA, landed.SHA, err
	}
	url, err := hubCloneURL(ctx, hb)
	if err != nil {
		return "", "", err
	}
	branch := fmt.Sprintf("revert/%d", n)
	refspec := "+HEAD:refs/heads/" + branch
	if ws.Hub == hub.KindGit {
		refspec = "HEAD:" + ws.DefaultBranch
	}
	code, out, err := h.gitWork(ctx, n, ws, hb, revertScript, ws.DefaultBranch, url, it.LandedSHA, refspec, committerName, committerEmail)
	switch {
	case err != nil:
		return "", "", err
	case code != 0:
		return "", "", withOutput(fmt.Sprintf("reverting %s: exit code %d", short(it.LandedSHA), code), out)
	}
	sha := lastLineOf(out)
	if ws.Hub == hub.KindGit {
		return sha, sha, nil
	}
	c, err := hb.OpenDraftChange(ctx, hub.DraftChange{Branch: branch, Base: ws.DefaultBranch,
		Title: fmt.Sprintf("Revert item %d: %s", n, it.Title),
		Body:  fmt.Sprintf("The landing of item %d broke %s; this reverts it.", n, ws.DefaultBranch)})
	if err != nil {
		return "", "", err
	}
	if err := hb.MarkReady(ctx, c); err != nil {
		return "", "", err
	}
	if err := report(hub.Check{Change: c.Number, SHA: sha}); err != nil {
		return "", "", err
	}
	landed, err := hb.Land(ctx, hub.Land{Change: c.Number, SHA: sha, Branch: branch})
	return sha, landed.SHA, err
}

// reapplyScript clones the default branch $0 of $1, prints its head,
// makes the item's branch $3 there, reverts the revert commit $2 on it
// as $4 <$5>, pushes the branch to $6 in place of the old one and prints
// it.
const reapplyScript = `mkdir -p "$HOME" && rm -rf repo && git clone --quiet --branch "$0" -- "$1" repo && cd repo &&
git rev-parse HEAD && git checkout --quiet -B "$3" &&
git -c user.name="$4" -c user.email="$5" revert --no-edit "$2" >/dev/null &&
git push --quiet --force -- "$6" "HEAD:refs/heads/$3" && git rev-parse HEAD`

// reapply answers the approve of a reverted item's plan: its branch is
// made again from the default branch with the change re-applied (a
// revert of its revert), its change is forgotten so that a new draft
// change is opened, and a rework starts whose finding is the health
// command's failure.
func (h *Handlers) reapply(ctx context.Context, it Item, by string) error {
	n := it.Number
	var revert, output string
	if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT revert_sha, health_output FROM outpost_items WHERE number = ?`, n).
		Scan(&revert, &output); err != nil {
		return err
	}
	if revert == "" {
		return errors.New("the item's revert is not known")
	}
	ws, err := workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, it.WorkspaceID)
	if err != nil {
		return err
	}
	hb, err := h.OpenHub(ws.Spec)
	if err != nil {
		return err
	}
	url, err := hubCloneURL(ctx, hb)
	if err != nil {
		return err
	}
	remote := it.ForkURL
	if remote == "" {
		remote = url
	}
	code, out, err := h.gitWork(ctx, n, ws, hb, reapplyScript, ws.DefaultBranch, url, revert, it.Branch,
		committerName, committerEmail, remote)
	switch {
	case err != nil:
		return err
	case code != 0:
		return withOutput(fmt.Sprintf("re-applying item %d: exit code %d", n, code), out)
	}
	base := strings.TrimSpace(strings.SplitN(strings.TrimSpace(out), "\n", 2)[0])
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if now, err := Load(ctx, tx, n); err != nil || now.State != StatePlanning || now.RevertedAt == "" {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET change = NULL, reverted_at = NULL, revert_sha = '',
			health_output = '', landed_sha = '', base_sha = ? WHERE number = ?`, base, n); err != nil {
			return err
		}
		return startRework(ctx, tx, n, []Finding{{ID: "H1", Source: SourceHealth, Text: msgBrokeMain, Output: output}},
			fmt.Sprintf("the plan was approved by %s; the change is re-applied on %s and reworked", by, ws.DefaultBranch))
	})
	if err == nil {
		h.Wake()
	}
	return err
}

package items

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// The kinds of decision a landing raises.
const (
	kindApproval = "approval"
	kindConflict = "conflict"
	kindPolicy   = "policy"
	kindMainRed  = "main_red"
	kindOrigin   = "origin"
)

// landingKinds are the kinds of the decisions of a landing an item waits
// on: none of the item's lands while one is open, and an earlier item
// with one does not hold the later ones back.
var landingKinds = []string{kindApproval, kindOrigin, kindConflict, kindPolicy}

// syncKept are the sync results that leave the default branch as Outpost
// may land on it.
var syncKept = []string{hub.SyncCreated, hub.SyncUpToDate, hub.SyncAhead, hub.SyncFastForward}

func init() {
	decisions.OnAnswer(kindPolicy, onPolicyAnswer)
	decisions.OnAnswer(kindMainRed, onMainRedAnswer)
	decisions.OnAnswer(kindOrigin, onOriginAnswer)
	decisions.OnAnswer(kindConflict, onConflictAnswer)
	decisions.OnAnswer(kindApproval, onApprovalAnswer)
}

// landingWorkspace is what the landing rule reads of a workspace.
type landingWorkspace struct {
	name, hub, state  string
	paused, weak      bool
	landingItem       int64
	healthySHA        string
	defaultBranch, id string
}

func readLandingWorkspace(ctx context.Context, q Querier, id string) (landingWorkspace, error) {
	w := landingWorkspace{id: id}
	err := q.QueryRowContext(ctx, `SELECT name, hub, state, paused, weak_policy, COALESCE(landing_item, 0), healthy_sha,
		default_branch FROM outpost_workspaces WHERE id = ?`, id).
		Scan(&w.name, &w.hub, &w.state, &w.paused, &w.weak, &w.landingItem, &w.healthySHA, &w.defaultBranch)
	return w, err
}

// tipUnchecked reports whether the landing waits for the health command
// on the tip the sync left: a fast-forward to a tip it has not passed on,
// and on a green workspace any tip it has not passed on, whichever sync
// moved it there.
func tipUnchecked(w landingWorkspace, sync hub.SyncResult) bool {
	if sync.Tip == w.healthySHA {
		return false
	}
	return sync.Default == hub.SyncFastForward || w.state == workspaces.StateGreen
}

// policyLacks names the check of Outpost's the workspace's policy no
// longer requires, as the landing reads it: on GitHub and GitLab only
// while its weak policy is not accepted, on Git never; "" for none.
func policyLacks(w landingWorkspace, p hub.Policy) string {
	switch {
	case w.hub == hub.KindGit:
		return ""
	case (w.hub == hub.KindGitHub || w.hub == hub.KindGitLab) && w.weak:
		return ""
	}
	return p.MissingCheck()
}

// policyHolds is why the policy, read before a landing, holds the
// workspace w: the hub's ItemsReason (a GitLab project that no longer
// merges with merge commits), else "the policy no longer requires
// <check>"; "" when it lets the landing go on.
func policyHolds(w landingWorkspace, p hub.Policy) string {
	if p.ItemsReason != "" {
		return p.ItemsReason
	}
	if check := policyLacks(w, p); check != "" {
		return "the policy no longer requires " + check
	}
	return ""
}

// WhyNotLand answers why item n may not land now, as the first condition
// it fails, in this order: the item is not landing or is held; its
// workspace is paused; the workspace is not green (a repair item lands
// whatever its colour); the policy no longer requires one of Outpost's
// checks; another item holds the workspace's landing (a repair item's may
// be the item it repairs); an item before it in landing order waits
// (repair items first, then by landing_at); an approval of the item is
// open; another decision of its landing is open; the sync left the
// default branch diverged, or on a tip the health command has not passed
// on. ok is true, with no reason, when it may.
func WhyNotLand(ctx context.Context, q Querier, n int64, sync hub.SyncResult, policy hub.Policy) (reason string, ok bool) {
	reason, err := whyNot(ctx, q, n, &sync, &policy)
	if err != nil {
		return err.Error(), false
	}
	return reason, reason == ""
}

// whyNot is WhyNotLand's rule, leaving out the policy when policy is nil
// and the sync when sync is nil; an error is a store that did not answer.
func whyNot(ctx context.Context, q Querier, n int64, sync *hub.SyncResult, policy *hub.Policy) (string, error) {
	it, err := Load(ctx, q, n)
	if err != nil {
		return "", err
	}
	switch {
	case it.Hold != "":
		return (&StateError{Is: it.Hold}).Error(), nil
	case it.State != StateLanding:
		return (&StateError{Is: it.State}).Error(), nil
	}
	w, err := readLandingWorkspace(ctx, q, it.WorkspaceID)
	if err != nil {
		return "", err
	}
	if reason := workspaceStops(w, it); reason != "" {
		return reason, nil
	}
	repair := it.RepairOf != 0
	if policy != nil {
		if policy.ItemsReason != "" {
			return policy.ItemsReason, nil
		}
		if check := policyLacks(w, *policy); check != "" {
			return "policy no longer requires " + check, nil
		}
	}
	if w.landingItem != 0 && w.landingItem != n && (!repair || w.landingItem != it.RepairOf) {
		return fmt.Sprintf("item %d is landing", w.landingItem), nil
	}
	first, err := firstWaiting(ctx, q, it.WorkspaceID)
	if err != nil {
		return "", err
	}
	if first != 0 && first != n {
		earlier, err := before(ctx, q, first, it)
		if err != nil {
			return "", err
		}
		if earlier {
			return fmt.Sprintf("item %d lands first", first), nil
		}
	}
	var approver string
	err = q.QueryRowContext(ctx, `SELECT COALESCE(u.username, a.to_id) FROM outpost_asks a LEFT JOIN users u ON u.id = a.to_id
		WHERE a.type = 'decision' AND a.kind = ? AND a.item_ref = ? AND a.state = 'open' ORDER BY a.created_at, a.id LIMIT 1`,
		kindApproval, Ref(n)).Scan(&approver)
	switch {
	case err == nil:
		return "waiting for approval by " + approver, nil
	case !errors.Is(err, sql.ErrNoRows):
		return "", err
	}
	var kind string
	err = q.QueryRowContext(ctx, `SELECT kind FROM outpost_asks WHERE type = 'decision' AND kind IN (?, ?, ?)
		AND item_ref = ? AND state = 'open' ORDER BY created_at, id LIMIT 1`, kindOrigin, kindConflict, kindPolicy, Ref(n)).Scan(&kind)
	switch {
	case err == nil:
		return "waiting for the " + kind + " decision", nil
	case !errors.Is(err, sql.ErrNoRows):
		return "", err
	}
	if sync != nil {
		switch {
		case sync.Default == hub.SyncDiverged:
			return "origin has diverged", nil
		case !slices.Contains(syncKept, sync.Default):
			return "the sync of " + w.defaultBranch + " answered " + sync.Default, nil
		case tipUnchecked(w, *sync):
			return fmt.Sprintf("the health command has not passed on %s", short(sync.Tip)), nil
		}
	}
	return "", nil
}

// landedOrLanding refuses a person's abandon of item n whose change is on
// the default branch, verifying or publishing (409 item is <state>), or
// whose land call is under way, the item holding its workspace's landing:
// Outpost reverts a landing only when its repair fails.
func landedOrLanding(ctx context.Context, q Querier, n int64) error {
	it, err := Load(ctx, q, n)
	if err != nil {
		return err
	}
	switch it.State {
	case StateVerifying, StatePublishing:
		return &StateError{Is: it.State}
	case StateLanding:
		var holds int
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM outpost_workspaces WHERE id = ? AND landing_item = ?`,
			it.WorkspaceID, n).Scan(&holds); err != nil {
			return err
		}
		if holds > 0 {
			return conflict(fmt.Sprintf("item %d's landing is under way", n))
		}
	}
	return nil
}

// workspaceStops is why the workspace stops the item's landing before
// its policy is read: it is paused, or, for an item that is not a repair
// item, not green; "" when it does not.
func workspaceStops(w landingWorkspace, it Item) string {
	switch {
	case w.paused:
		return msgWorkspacePaused(w.name)
	case w.state != workspaces.StateGreen && it.RepairOf == 0:
		return fmt.Sprintf("workspace %s is %s", w.name, w.state)
	}
	return ""
}

// landNow serves POST /items/:n/land for the owner or an Admin: 202 with
// the item when it may land, the loop woken to land it; else 409 with the
// first condition it does not meet, the policy read and the default
// branch synced for the answer. A hub that does not answer is 502.
func (h *Handlers) landNow(c echo.Context) error {
	me, err := h.callerOf(c)
	if err != nil {
		return err
	}
	it, err := h.ownerOrAdmin(c, me)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	switch {
	case it.Hold != "":
		return conflict((&StateError{Is: it.Hold}).Error())
	case it.State != StateLanding:
		return conflict((&StateError{Is: it.State}).Error())
	}
	w, err := readLandingWorkspace(ctx, h.DB.SqlDB, it.WorkspaceID)
	if err != nil {
		return err
	}
	if reason := workspaceStops(w, it); reason != "" {
		return conflict(reason)
	}
	ws, err := workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, it.WorkspaceID)
	if err != nil {
		return err
	}
	hb, err := h.OpenHub(ws.Spec)
	if err != nil {
		return err
	}
	policy, err := hb.Policy(ctx)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadGateway, firstLine("reading the policy: "+err.Error()))
	}
	// The conditions up to the sync's are answered before the sync runs.
	if reason, err := whyNot(ctx, h.DB.SqlDB, it.Number, nil, &policy); err != nil || reason != "" {
		if err != nil {
			return err
		}
		return conflict(reason)
	}
	sync, err := hb.Sync(ctx, ws.DefaultBranch)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadGateway, firstLine("syncing "+ws.DefaultBranch+": "+err.Error()))
	}
	if reason, ok := WhyNotLand(ctx, h.DB.SqlDB, it.Number, sync, policy); !ok {
		return conflict(reason)
	}
	h.Wake()
	return h.answerItem(c, http.StatusAccepted, it.Number)
}

// landingOrder orders a workspace's landing items: repair items first,
// then by when they moved into landing, then by number.
const landingOrder = `ORDER BY repair_of IS NULL, landing_at, number`

// waitsClause selects the landing items that wait: no hold and no open
// decision of their landing.
var waitsClause = `state = 'landing' AND hold = '' AND NOT EXISTS (SELECT 1 FROM outpost_asks a
	WHERE a.type = 'decision' AND a.item_ref = CAST(outpost_items.number AS TEXT) AND a.state = 'open'
	AND a.kind IN ('` + strings.Join(landingKinds, "', '") + `'))`

// firstWaiting is the first item of the workspace in landing order that
// waits, 0 for none.
func firstWaiting(ctx context.Context, q Querier, workspaceID string) (int64, error) {
	var n int64
	err := q.QueryRowContext(ctx, `SELECT number FROM outpost_items WHERE workspace_id = ? AND `+waitsClause+` `+landingOrder+` LIMIT 1`,
		workspaceID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// before reports whether item m comes before it in landing order.
func before(ctx context.Context, q Querier, m int64, it Item) (bool, error) {
	other, err := Load(ctx, q, m)
	if err != nil {
		return false, err
	}
	if (other.RepairOf != 0) != (it.RepairOf != 0) {
		return other.RepairOf != 0, nil
	}
	if other.LandingAt != it.LandingAt {
		return other.LandingAt < it.LandingAt, nil
	}
	return other.Number < it.Number, nil
}

// landPass verifies the landed items of each workspace that has some,
// reverts the landings due to be, publishes the verified ones, then
// attempts the landing of its first waiting item, in a goroutine of
// the workspace's own unless one runs; with wait it waits for them.
func (h *Handlers) landPass(ctx context.Context, wait bool) {
	rows, err := h.DB.SqlDB.QueryContext(ctx, `SELECT DISTINCT workspace_id FROM outpost_items WHERE (`+waitsClause+`)
		OR `+verifying+` OR revert_due = 1 OR `+publishing+` ORDER BY workspace_id`)
	if err != nil {
		h.log().Warn("items: reading the landings", "error", err)
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	done := make(chan struct{}, len(ids))
	started := 0
	for _, id := range ids {
		h.mu.Lock()
		if _, running := h.landing[id]; h.closed || running {
			h.mu.Unlock()
			continue
		}
		if h.landing == nil {
			h.landing = map[string]context.CancelFunc{}
		}
		// The pass outlives the tick that started it; Stop cancels it.
		wctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		h.landing[id] = cancel
		h.wg.Add(1)
		h.mu.Unlock()
		started++
		go func() {
			defer h.wg.Done()
			defer func() {
				h.mu.Lock()
				delete(h.landing, id)
				h.mu.Unlock()
				cancel()
				done <- struct{}{}
			}()
			if err := h.verifyWorkspace(wctx, id); err != nil {
				h.log().Warn("items: verifying a landing", "workspace", id, "error", err)
			}
			if err := h.revertWorkspace(wctx, id); err != nil {
				h.log().Warn("items: reverting a landing", "workspace", id, "error", err)
			}
			if err := h.publishWorkspace(wctx, id); err != nil {
				h.log().Warn("items: publishing", "workspace", id, "error", err)
			}
			if err := h.landWorkspace(wctx, id); err != nil {
				h.log().Warn("items: a landing", "workspace", id, "error", err)
			}
		}()
	}
	if wait {
		for range started {
			<-done
		}
	}
}

// landWorkspace attempts the landing of the workspace's first waiting
// item: it reads the policy, holding the workspace when the policy lacks
// Outpost's checks; syncs the default branch, running the health command
// once on a tip it has not passed on and turning the workspace red when
// it fails there; and lands the item when WhyNotLand allows it. A hub or
// engine that does not answer records nothing: the next tick tries again.
func (h *Handlers) landWorkspace(ctx context.Context, wsID string) error {
	n, err := firstWaiting(ctx, h.DB.SqlDB, wsID)
	if err != nil || n == 0 {
		return err
	}
	if reason, err := whyNot(ctx, h.DB.SqlDB, n, nil, nil); err != nil || reason != "" {
		return err
	}
	if recent, err := h.attemptedWithin(ctx, n); err != nil || recent {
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
	w, err := readLandingWorkspace(ctx, h.DB.SqlDB, wsID)
	if err != nil {
		return err
	}
	policy, err := hb.Policy(ctx)
	if err != nil {
		return fmt.Errorf("reading the policy: %w", err)
	}
	if reason := policyHolds(w, policy); reason != "" {
		return h.holdForPolicy(ctx, w, n, reason)
	}
	sync, err := hb.Sync(ctx, ws.DefaultBranch)
	if err != nil {
		return h.syncFailed(ctx, ws.ID, n, err)
	}
	if err := h.syncWorked(ctx, ws.ID); err != nil {
		return err
	}
	if sync.Default == hub.SyncDiverged {
		// The item waits on the answer: whyNot finds the decision open.
		return h.askOrigin(ctx, ws.ID, n, "origin has diverged from "+ws.DefaultBranch)
	}
	if slices.Contains(syncKept, sync.Default) && tipUnchecked(w, sync) {
		ok, reason, err := workspaces.RunHealth(ctx, h.engine(), hb, ws, sync.Tip)
		if err != nil {
			return fmt.Errorf("running the health command on %s: %w", short(sync.Tip), err)
		}
		if !ok {
			return h.turnRed(ctx, w, n, sync.Tip, reason)
		}
		if err := h.setHealthy(ctx, wsID, sync.Tip); err != nil {
			return err
		}
	}
	if _, ok := WhyNotLand(ctx, h.DB.SqlDB, n, sync, policy); !ok {
		return nil
	}
	it, err := Load(ctx, h.DB.SqlDB, n)
	if err != nil {
		return err
	}
	v, err := LatestVersion(ctx, h.DB.SqlDB, n)
	if err != nil {
		return err
	}
	if v == nil {
		return fmt.Errorf("item %d has no version to land", n)
	}
	if ready, err := h.approved(ctx, ws, hb, it, v); err != nil || !ready {
		return err
	}
	return h.land(ctx, w, ws, hb, it, v)
}

// tick is the loop's tick: ItemTick when the options give none.
func (h *Handlers) tick() time.Duration {
	if h.Options.ItemTick > 0 {
		return h.Options.ItemTick
	}
	return ItemTick
}

// attemptedWithin reports whether item n's last land attempt is less
// than a tick old on the server's clock: an item is attempted once a
// tick.
func (h *Handlers) attemptedWithin(ctx context.Context, n int64) (bool, error) {
	var last sql.NullString
	if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT MAX(created_at) FROM outpost_item_lands WHERE item_number = ?`, n).
		Scan(&last); err != nil || !last.Valid {
		return false, err
	}
	at, err := time.Parse(audit.TimeLayout, last.String)
	if err != nil {
		return false, err
	}
	return clock.From(ctx)().Sub(at) < h.tick(), nil
}

// setHealthy records sha as the last head the health command passed on.
func (h *Handlers) setHealthy(ctx context.Context, wsID, sha string) error {
	_, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_workspaces SET healthy_sha = ? WHERE id = ?`, sha, wsID)
	return err
}

// The results of a land attempt.
const (
	landResultLanded   = "landed"
	landResultConflict = "conflict"
	landResultFailed   = "failed"
	landResultBlocked  = "policy_blocked"
)

// CheckRelease is the check Outpost reports passed on a version it is
// about to land.
const CheckRelease = "outpost-release"

// maxLandFailures is how many failed land attempts in a row raise origin.
const maxLandFailures = 3

// msgConflictFinding is the text of a landing conflict's finding, whose
// output is the attempt's reason.
const msgConflictFinding = "landing conflicts with main"

// SourceConflict is the source of a landing conflict's finding.
const SourceConflict = "conflict"

// land takes the workspace's landing for the item, unless it is a repair
// item, reports outpost-release passed on the version and lands it: on
// Git by merging it here, elsewhere through the hub. The attempt is
// recorded with its result.
func (h *Handlers) land(ctx context.Context, w landingWorkspace, ws workspaces.Session, hb hub.Hub, it Item, v *Version) error {
	n := it.Number
	if it.RepairOf == 0 {
		res, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_workspaces SET landing_item = ?
			WHERE id = ? AND (landing_item IS NULL OR landing_item = ?)`, n, ws.ID, n)
		if err != nil {
			return err
		}
		if taken, err := res.RowsAffected(); err != nil || taken == 0 {
			return err
		}
	}
	h.reportOutside(ctx, n, v, CheckRelease, hub.CheckPassed, fmt.Sprintf("version %d may land", v.Number))
	var landed hub.Landed
	var err error
	if ws.Hub == hub.KindGit {
		landed, err = h.mergeHere(ctx, ws, hb, it, v)
	} else {
		l := hub.Land{SHA: v.SHA, Branch: Branch(n)}
		if it.Change != nil {
			l.Change = it.Change.Number
		}
		if v.HubVersion != nil {
			l.HubVersion = *v.HubVersion
		}
		landed, err = hb.Land(ctx, l)
		// An answer lost after the hub landed the change, or a landing
		// tried again after one, is the landing.
		if err != nil && l.Change != 0 {
			if sha, lerr := hb.ChangeLanded(ctx, l.Change); lerr == nil && sha != "" {
				landed, err = hub.Landed{SHA: sha}, nil
			}
		}
	}
	if err != nil && ctx.Err() != nil {
		// A landing cut short by a stop records nothing: the next start
		// tries again, and finds the change landed if it did.
		return ctx.Err()
	}
	result, reason := landResultLanded, ""
	switch {
	case errors.Is(err, hub.ErrConflict):
		result, reason = landResultConflict, err.Error()
	case errors.Is(err, hub.ErrPolicyBlocked):
		result, reason = landResultBlocked, err.Error()
	case err != nil:
		result, reason = landResultFailed, err.Error()
	}
	// What the hub did is recorded even when a stop comes meanwhile.
	rec := context.WithoutCancel(ctx)
	err = events.WithTx(rec, h.DB.SqlDB, func(tx *sql.Tx) error {
		return h.recordLanding(rec, tx, w, n, v.Number, result, reason, landed.SHA)
	})
	if err == nil {
		h.Wake()
	}
	return err
}

// recordLanding records item n's land attempt of the version with its
// result in tx: a landing moves the item to verifying with the commit it
// made and clears its counts; a conflict reworks the item with a
// conflict finding, or, at the second in a row, asks its owner; a
// landing the policy blocks holds the workspace; a failure counts, and
// the third in a row asks every Admin about origin. An attempt that did
// not land releases the workspace's landing.
func (h *Handlers) recordLanding(ctx context.Context, tx *sql.Tx, w landingWorkspace, n int64, version int, result, reason, sha string) error {
	if ok, err := live(ctx, tx, n); err != nil || !ok {
		return err
	}
	it, err := Load(ctx, tx, n)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_item_lands (item_number, version, attempt, result, reason, created_at)
		VALUES (?, ?, (SELECT COUNT(*) + 1 FROM outpost_item_lands WHERE item_number = ?), ?, ?, ?)`,
		n, version, n, result, reason, format(clock.From(ctx)())); err != nil {
		return err
	}
	if result == landResultLanded {
		if err := Move(ctx, tx, n, EventLanded); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE outpost_items SET landed_sha = ?, conflicts = 0, land_failures = 0 WHERE number = ?`, sha, n)
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE outpost_workspaces SET landing_item = NULL WHERE landing_item = ?`, n); err != nil {
		return err
	}
	switch result {
	case landResultConflict:
		conflicts := it.Conflicts + 1
		// A conflict ends a row of failures.
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET conflicts = ?, land_failures = 0 WHERE number = ?`, conflicts, n); err != nil {
			return err
		}
		if conflicts >= 2 {
			_, err := decisions.Create(ctx, tx, decisions.New{
				Kind: kindConflict, ItemRef: Ref(n), To: it.OwnerID,
				Title: fmt.Sprintf("Item %d conflicts with main again", n),
				Body: fmt.Sprintf("Version %d of item %d conflicts with main, after a rework for the last conflict:\n\n%s\n\n"+
					"Retry lands it again; take over to resolve it yourself.", version, n, reason),
			})
			return err
		}
		return startRework(ctx, tx, n, []Finding{{
			ID: fmt.Sprintf("C%d-1", conflicts), Source: SourceConflict, Text: msgConflictFinding, Output: reason,
		}}, fmt.Sprintf("version %d conflicts with main; a rework answers it", version))
	case landResultBlocked:
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET land_failures = 0 WHERE number = ?`, n); err != nil {
			return err
		}
		if w.state != workspaces.StateGreen {
			return nil
		}
		return h.askPolicy(ctx, tx, w, n, reason)
	}
	failures := it.LandFailures + 1
	if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET land_failures = ? WHERE number = ?`, failures, n); err != nil {
		return err
	}
	if failures < maxLandFailures {
		return nil
	}
	reasons, err := lastReasons(ctx, tx, n, failures)
	if err != nil {
		return err
	}
	var open int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM outpost_asks WHERE type = 'decision' AND kind = ? AND item_ref = ?
		AND state = 'open'`, kindOrigin, Ref(n)).Scan(&open); err != nil || open > 0 {
		return err
	}
	return AskAdmins(ctx, tx, kindOrigin, Ref(n), fmt.Sprintf("Item %d fails to land on %s", n, w.name),
		fmt.Sprintf("The last %d land attempts of item %d on workspace %s failed:\n\n%s\n\nRetry tries again.",
			failures, n, w.name, strings.Join(reasons, "\n")), nil)
}

// lastReasons are the reasons of item n's last k failed land attempts,
// the oldest first, each as a list line.
func lastReasons(ctx context.Context, q Querier, n int64, k int) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT reason FROM (SELECT attempt, reason FROM outpost_item_lands WHERE item_number = ?
		AND result = 'failed' ORDER BY attempt DESC LIMIT ?) ORDER BY attempt`, n, k)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, "- "+r)
	}
	return out, rows.Err()
}

// landPrefix begins the names of the containers and volumes of the git
// work of a landing.
const landPrefix = "outpost-land-"

// gitWork runs sh -c script with the args in a container of the
// workspace's image of its own, on a volume of its own mounted at
// VolumeMount, with the hub's credential, and answers its exit code and
// output. The container and the volume are removed whatever happens.
func (h *Handlers) gitWork(ctx context.Context, n int64, ws workspaces.Session, hb hub.Hub, script string, args ...string) (int, string, error) {
	eng := h.engine()
	name := fmt.Sprintf("%si%d-%s", landPrefix, n, uuid.NewString())
	if err := eng.CreateVolume(ctx, name); err != nil {
		return 0, "", err
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := eng.RemoveVolume(rctx, name); err != nil {
			slog.Warn("items: removing a landing's volume", "volume", name, "error", err)
		}
	}()
	id, err := eng.Start(ctx, engine.ContainerSpec{Name: name, Image: ws.Image, Volumes: map[string]string{name: VolumeMount},
		CPUs: h.Options.CPUs, MemoryMB: h.Options.MemoryMB, Network: h.Options.Network})
	if err != nil {
		return 0, "", err
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := eng.Remove(rctx, id); err != nil {
			slog.Warn("items: removing a landing's container", "container", id, "error", err)
		}
	}()
	return h.runExec(ctx, id, engine.ExecSpec{
		Cmd: append([]string{"sh", "-c", script}, args...), Env: baseEnv(hb.CloneEnv()), Workdir: VolumeMount,
	}, nil)
}

// The exit codes of mergeScript beside 0 and git's own.
const (
	mergeConflict = 11
	mergeSetup    = 10
)

// mergeScript clones the default branch $0 of $1, fetches the item's
// branch $4, merges the version $2 with a merge commit of item $3 by $5
// <$6>, aborting a merge that conflicts (exit 11), pushes the merge to
// the default branch and prints it.
const mergeScript = `mkdir -p "$HOME" && rm -rf repo && git clone --quiet --branch "$0" -- "$1" repo && cd repo &&
git fetch --quiet origin "+refs/heads/$4:refs/remotes/item/$4" || exit 10
if ! git -c user.name="$5" -c user.email="$6" merge --no-ff --quiet -m "Merge item $3" "$2"; then
  if git rev-parse -q --verify MERGE_HEAD >/dev/null; then git merge --abort; exit 11; fi
  exit 10
fi
git push --quiet origin "HEAD:$0" && git rev-parse HEAD`

// mergeHere lands the version on a plain Git workspace: a merge commit of
// exactly the version's commit, pushed to the default branch. A merge
// that conflicts wraps hub.ErrConflict; a push refused is a failure.
func (h *Handlers) mergeHere(ctx context.Context, ws workspaces.Session, hb hub.Hub, it Item, v *Version) (hub.Landed, error) {
	url, err := hubCloneURL(ctx, hb)
	if err != nil {
		return hub.Landed{}, err
	}
	code, out, err := h.gitWork(ctx, it.Number, ws, hb, mergeScript, ws.DefaultBranch, url, v.SHA, Ref(it.Number),
		it.Branch, committerName, committerEmail)
	switch {
	case err != nil:
		return hub.Landed{}, err
	case code == mergeConflict:
		return hub.Landed{}, fmt.Errorf("%w: %s", hub.ErrConflict, strings.TrimSpace(engine.LastLines(out, 20)))
	case code != 0:
		return hub.Landed{}, withOutput(fmt.Sprintf("merging version %d: exit code %d", v.Number, code), out)
	}
	return hub.Landed{SHA: lastLineOf(out)}, nil
}

// lastLineOf is the last line of out that is not empty.
func lastLineOf(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// touchedScript clones the default branch $0 of $1, fetches the item's
// branch $3 from $2 and lists the files the commit $4 changed since it
// left the default branch.
const touchedScript = `mkdir -p "$HOME" && rm -rf repo && git clone --quiet --branch "$0" -- "$1" repo && cd repo &&
git fetch --quiet -- "$2" "+refs/heads/$3:refs/remotes/item/$3" && git diff --name-only "$(git merge-base "origin/$0" "$4")" "$4"`

// approved reports whether the version may land as far as the protected
// paths' approvers go: a workspace with no approver needs none; the
// version's approvals all approved, it may; open ones, it waits. The
// first time, the files the version touches are matched against the
// paths with an approver, and each approver of a matching path is asked
// to approve, naming the files, the version then waiting.
func (h *Handlers) approved(ctx context.Context, ws workspaces.Session, hb hub.Hub, it Item, v *Version) (bool, error) {
	paths, err := workspaces.ProtectedPaths(ctx, h.DB.SqlDB, ws.ID)
	if err != nil {
		return false, err
	}
	var rules []workspaces.ProtectedPath
	for _, p := range paths {
		if p.ApproverID != nil {
			rules = append(rules, p)
		}
	}
	if len(rules) == 0 {
		return true, nil
	}
	var total, approvedN int
	if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE state = 'approved')
		FROM outpost_item_approvals WHERE item_number = ? AND version = ?`, it.Number, v.Number).Scan(&total, &approvedN); err != nil {
		return false, err
	}
	if total > 0 {
		return total == approvedN, nil
	}
	url, err := hubCloneURL(ctx, hb)
	if err != nil {
		return false, err
	}
	remote := it.ForkURL
	if remote == "" {
		remote = url
	}
	code, out, err := h.gitWork(ctx, it.Number, ws, hb, touchedScript, ws.DefaultBranch, url, remote, it.Branch, v.SHA)
	if err != nil {
		return false, err
	}
	if code != 0 {
		return false, withOutput(fmt.Sprintf("listing the files of version %d: exit code %d", v.Number, code), out)
	}
	byApprover := map[string][]string{}
	for _, file := range strings.Split(strings.TrimSpace(out), "\n") {
		if file = strings.TrimSpace(file); file == "" {
			continue
		}
		for _, p := range rules {
			if matchesAny(p.Glob, []string{file}) && !slices.Contains(byApprover[*p.ApproverID], file) {
				byApprover[*p.ApproverID] = append(byApprover[*p.ApproverID], file)
			}
		}
	}
	if len(byApprover) == 0 {
		return true, nil
	}
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if ok, err := live(ctx, tx, it.Number); err != nil || !ok {
			return err
		}
		for _, approver := range slices.Sorted(maps.Keys(byApprover)) {
			files := byApprover[approver]
			d, err := decisions.Create(ctx, tx, decisions.New{
				Kind: kindApproval, ItemRef: Ref(it.Number), To: approver,
				Title: fmt.Sprintf("Approve the landing of item %d: %s", it.Number, it.Title),
				Body: fmt.Sprintf("Version %d of item %d touches protected paths you approve:\n\n- %s\n\n"+
					"Approve lands it; reject sends it back to its implementer with your comment.",
					v.Number, it.Number, strings.Join(files, "\n- ")),
			})
			if err != nil {
				return err
			}
			raw, _ := json.Marshal(files)
			if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_item_approvals (item_number, version, approver_id, paths,
				decision_id, state, created_at) VALUES (?, ?, ?, ?, ?, 'open', ?)`,
				it.Number, v.Number, approver, string(raw), d.ID, format(clock.From(ctx)())); err != nil {
				return err
			}
		}
		return nil
	})
	return false, err
}

// holdForPolicy holds the green workspace w, whose policy holds its
// landings for the reason, and asks every Admin about it on item n's
// behalf; a workspace already held or red is left as it is.
func (h *Handlers) holdForPolicy(ctx context.Context, w landingWorkspace, n int64, reason string) error {
	if w.state != workspaces.StateGreen {
		return nil
	}
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		return h.askPolicy(ctx, tx, w, n, reason)
	})
}

// askPolicy holds the workspace w in tx for the reason and raises a
// policy decision to every Admin on item n's behalf: adopt or recheck on
// Parley, recheck alone on GitHub, whose protection Outpost does not
// write.
func (h *Handlers) askPolicy(ctx context.Context, tx *sql.Tx, w landingWorkspace, n int64, reason string) error {
	if err := workspaces.SetState(ctx, tx, w.id, workspaces.StateHeld, reason); err != nil {
		return err
	}
	options := []string{"adopt", "recheck"}
	if w.hub != hub.KindParley {
		options = []string{"recheck"}
	}
	return AskAdmins(ctx, tx, kindPolicy, Ref(n), "Workspace "+w.name+" is held: "+reason,
		fmt.Sprintf("Item %d cannot land on workspace %s: %s. Nothing lands there until a recheck finds the checks required.",
			n, w.name, reason), options)
}

// turnRed turns the workspace w red, as the health command failed on the
// tip with the reason, and raises main_red to every Admin on item n's
// behalf; a workspace that is red already is left as it is.
func (h *Handlers) turnRed(ctx context.Context, w landingWorkspace, n int64, tip, reason string) error {
	if w.state == workspaces.StateRed {
		return nil
	}
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		return h.askMainRed(ctx, tx, w, n, tip, reason)
	})
}

// askMainRed sets the workspace w red in tx, the health command having
// failed on tip with the reason, and raises main_red to every Admin on
// item n's behalf.
func (h *Handlers) askMainRed(ctx context.Context, tx *sql.Tx, w landingWorkspace, n int64, tip, reason string) error {
	text := fmt.Sprintf("health failed on %s: %s", short(tip), reason)
	if err := workspaces.SetState(ctx, tx, w.id, workspaces.StateRed, text); err != nil {
		return err
	}
	return AskAdmins(ctx, tx, kindMainRed, Ref(n), fmt.Sprintf("The default branch of %s is red at %s", w.name, short(tip)),
		fmt.Sprintf("The health command failed on %s, the tip of %s of workspace %s:\n\n%s\n\nNothing lands there until it passes. "+
			"Resume runs it again on the tip.", tip, w.defaultBranch, w.name, reason), nil)
}

// AskAdmins raises the decision of the kind about the item itemRef to
// every Admin of the team in tx, one each, with the options given (nil:
// the kind's). The answer handlers of policy, main_red and origin cancel
// the others when one is answered.
func AskAdmins(ctx context.Context, tx *sql.Tx, kind, itemRef, title, body string, options []string) error {
	rows, err := tx.QueryContext(ctx, `SELECT m.user_id FROM org_members m JOIN outpost_team t ON t.org_id = m.org_id
		JOIN users u ON u.id = m.user_id WHERE u.role = 'admin' ORDER BY m.user_id`)
	if err != nil {
		return err
	}
	var admins []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		admins = append(admins, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range admins {
		if _, err := decisions.Create(ctx, tx, decisions.New{
			Kind: kind, ItemRef: itemRef, Title: title, Body: body, To: id, Options: options,
		}); err != nil {
			return err
		}
	}
	return nil
}

// cancelSiblings cancels in tx the open decisions of d's kind and item,
// the ones that went to the other Admins with d: an answer to one of
// them is then refused as cancelled, so d's answer alone acts.
func cancelSiblings(ctx context.Context, tx *sql.Tx, d decisions.Decision) error {
	_, err := tx.ExecContext(ctx, `UPDATE outpost_asks SET state = ? WHERE type = 'decision' AND kind = ? AND item_ref = ?
		AND state = ? AND id <> ?`, asks.StateCancelled, d.Kind, d.ItemRef, asks.StateOpen, d.ID)
	return err
}

// workspaceOf is the workspace of the item a decision is about.
func workspaceOf(ctx context.Context, q Querier, itemRef string) (landingWorkspace, int64, error) {
	var n int64
	if _, err := fmt.Sscan(itemRef, &n); err != nil {
		return landingWorkspace{}, 0, err
	}
	it, err := Load(ctx, q, n)
	if err != nil {
		return landingWorkspace{}, 0, err
	}
	w, err := readLandingWorkspace(ctx, q, it.WorkspaceID)
	return w, n, err
}

// onPolicyAnswer answers a policy decision, cancelling the ones that
// went to the other Admins with it: adopt writes Outpost's checks into
// the hub's policy first, then both recheck the workspace. On GitHub,
// whose recheck never holds, a protection that still lacks the checks
// without an accepted weak policy keeps it held without a recheck. A
// workspace still held gets a new policy decision.
func onPolicyAnswer(ctx context.Context, d decisions.Decision, a decisions.Answer) error {
	h := handlersOf(ctx)
	if h == nil {
		return nil
	}
	if err := events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error { return cancelSiblings(ctx, tx, d) }); err != nil {
		return err
	}
	w, n, err := workspaceOf(ctx, h.DB.SqlDB, d.ItemRef)
	if err != nil {
		return err
	}
	ws, err := workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, w.id)
	if err != nil {
		return err
	}
	hb, err := h.OpenHub(ws.Spec)
	if err != nil {
		return err
	}
	if a.Option == "adopt" {
		if err := hb.AdoptPolicy(ctx); err != nil {
			return h.askAgain(ctx, w, n, "adopting the policy failed: "+err.Error())
		}
	}
	if w.hub == hub.KindGitHub || w.hub == hub.KindGitLab {
		// GitHub's and GitLab's rechecks never hold a workspace, so the
		// policy is read first: one still holding the landings keeps it
		// held, never green for a moment.
		p, err := hb.Policy(ctx)
		if err != nil {
			return h.askAgain(ctx, w, n, "reading the protection failed: "+err.Error())
		}
		if reason := policyHolds(w, p); reason != "" {
			return h.askAgain(ctx, w, n, reason)
		}
	}
	out, err := h.workspaceHandlers().Recheck(ctx, w.id)
	if err != nil {
		return h.askAgain(ctx, w, n, "the recheck failed: "+err.Error())
	}
	if out.State == workspaces.StateHeld {
		return h.askAgain(ctx, w, n, out.Reason)
	}
	h.Wake()
	return nil
}

// askAgain holds the workspace w with the reason and raises a new policy
// decision to every Admin on item n's behalf.
func (h *Handlers) askAgain(ctx context.Context, w landingWorkspace, n int64, reason string) error {
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if err := workspaces.SetState(ctx, tx, w.id, workspaces.StateHeld, reason); err != nil {
			return err
		}
		options := []string{"adopt", "recheck"}
		if w.hub != hub.KindParley {
			options = []string{"recheck"}
		}
		return AskAdmins(ctx, tx, kindPolicy, Ref(n), "Workspace "+w.name+" is still held",
			fmt.Sprintf("Item %d cannot land on workspace %s: %s.", n, w.name, reason), options)
	})
}

// onMainRedAnswer answers a main_red decision, cancelling the ones that
// went to the other Admins with it: resume syncs the default branch and runs the health
// command on its tip; the workspace turns green, the tip recorded as
// healthy, when it passes, and stays red with a new main_red when it
// fails or cannot run.
func onMainRedAnswer(ctx context.Context, d decisions.Decision, a decisions.Answer) error {
	h := handlersOf(ctx)
	if h == nil {
		return nil
	}
	if err := events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error { return cancelSiblings(ctx, tx, d) }); err != nil {
		return err
	}
	return h.resumeRed(ctx, d.ItemRef)
}

// resumeRed syncs the default branch of the item itemRef's workspace and
// runs the health command on its tip: green, with the tip as its healthy
// head, when it passes; else red again with a new main_red.
func (h *Handlers) resumeRed(ctx context.Context, itemRef string) error {
	w, n, err := workspaceOf(ctx, h.DB.SqlDB, itemRef)
	if err != nil {
		return err
	}
	ws, err := workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, w.id)
	if err != nil {
		return err
	}
	hb, err := h.OpenHub(ws.Spec)
	if err != nil {
		return err
	}
	sync, err := hb.Sync(ctx, ws.DefaultBranch)
	var ok bool
	var reason string
	if err == nil {
		ok, reason, err = workspaces.RunHealth(ctx, h.engine(), hb, ws, sync.Tip)
	}
	if err != nil {
		reason = "the health command could not run: " + err.Error()
	}
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if !ok {
			return h.askMainRed(ctx, tx, w, n, sync.Tip, reason)
		}
		if err := workspaces.SetState(ctx, tx, w.id, workspaces.StateGreen, ""); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE outpost_workspaces SET healthy_sha = ? WHERE id = ?`, sync.Tip, w.id)
		return err
	})
	if err == nil && ok {
		h.Wake()
	}
	return err
}

// workspaceHandlers are the workspace handlers a recheck runs through.
func (h *Handlers) workspaceHandlers() *workspaces.Handlers {
	return &workspaces.Handlers{DB: h.DB, Vault: h.Vault, Engine: h.Engine, OpenHub: h.OpenHub, TeamID: h.TeamID}
}

// itemOf is the item a decision is about, 0 for a task's decision.
func itemOf(d decisions.Decision) int64 {
	n, err := strconv.ParseInt(d.ItemRef, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// onOriginAnswer answers an origin decision, cancelling the ones that
// went to the other Admins with it: retry restarts the item's count of
// failed land attempts, and the next tick tries again.
func onOriginAnswer(ctx context.Context, d decisions.Decision, a decisions.Answer) error {
	h, n := handlersOf(ctx), itemOf(d)
	if h == nil || n == 0 {
		return nil
	}
	err := events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if err := cancelSiblings(ctx, tx, d); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET land_failures = 0 WHERE number = ?`, n); err != nil {
			return err
		}
		return addNotice(ctx, tx, n, "landing is retried by "+usernameOf(ctx, tx, a.By))
	})
	if err == nil {
		h.Wake()
	}
	return err
}

// onConflictAnswer answers the owner's conflict decision: retry clears
// the count of conflicts and lands the version again; abandon and
// take_over act on the item.
func onConflictAnswer(ctx context.Context, d decisions.Decision, a decisions.Answer) error {
	h, n := handlersOf(ctx), itemOf(d)
	if h == nil || n == 0 {
		return nil
	}
	by := usernameOf(ctx, h.DB.SqlDB, a.By)
	switch a.Option {
	case "retry":
		err := events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET conflicts = 0 WHERE number = ?`, n); err != nil {
				return err
			}
			return addNotice(ctx, tx, n, "landing is retried by "+by)
		})
		if err == nil {
			h.Wake()
		}
		return err
	case "abandon":
		return h.abandon(ctx, n, a.By)
	case "take_over":
		return h.takeOver(ctx, n, by)
	}
	return nil
}

// onApprovalAnswer answers an approver's approval of an item's version:
// approve records it, the version landing once every approver approved;
// reject cancels the version's other approvals and reworks the item with
// the comment as a person's finding; abandon abandons the item.
func onApprovalAnswer(ctx context.Context, d decisions.Decision, a decisions.Answer) error {
	h, n := handlersOf(ctx), itemOf(d)
	if h == nil || n == 0 {
		return nil
	}
	by := usernameOf(ctx, h.DB.SqlDB, a.By)
	switch a.Option {
	case "approve":
		_, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_item_approvals SET state = 'approved' WHERE decision_id = ?`, d.ID)
		if err == nil {
			h.Wake()
		}
		return err
	case "reject":
		err := events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
			var version int
			if err := tx.QueryRowContext(ctx, `SELECT version FROM outpost_item_approvals WHERE decision_id = ?`, d.ID).Scan(&version); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_item_approvals SET state = 'rejected' WHERE decision_id = ?`, d.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_asks SET state = ? WHERE state = ? AND id IN
				(SELECT decision_id FROM outpost_item_approvals WHERE item_number = ? AND version = ? AND decision_id <> ?)`,
				asks.StateCancelled, asks.StateOpen, n, version, d.ID); err != nil {
				return err
			}
			it, err := Load(ctx, tx, n)
			if err != nil || it.State != StateLanding {
				return err
			}
			return startRework(ctx, tx, n, []Finding{{
				ID: fmt.Sprintf("P%d", it.FindingsCount+1), Source: SourcePerson, Text: a.Comment,
			}}, fmt.Sprintf("version %d was rejected by %s", version, by))
		})
		if err == nil {
			h.Wake()
		}
		return err
	case "abandon":
		return h.abandon(ctx, n, a.By)
	}
	return nil
}

// listLands serves GET /items/:n/lands: the item's land attempts as a
// JSON array, the first first.
func (h *Handlers) listLands(c echo.Context) error {
	n, err := number(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	if _, err := Load(ctx, h.DB.SqlDB, n); err != nil {
		return answer(err)
	}
	rows, err := h.DB.SqlDB.QueryContext(ctx, `SELECT item_number, version, attempt, result, reason, created_at
		FROM outpost_item_lands WHERE item_number = ? ORDER BY attempt`, n)
	if err != nil {
		return err
	}
	defer rows.Close()
	type attempt struct {
		ItemNumber int64  `json:"item_number"`
		Version    int    `json:"version"`
		Attempt    int    `json:"attempt"`
		Result     string `json:"result"`
		Reason     string `json:"reason"`
		CreatedAt  string `json:"created_at"`
	}
	out := []attempt{}
	for rows.Next() {
		var a attempt
		if err := rows.Scan(&a.ItemNumber, &a.Version, &a.Attempt, &a.Result, &a.Reason, &a.CreatedAt); err != nil {
			return err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, out)
}

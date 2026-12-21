package items

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/decisions"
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
// and on a hub that follows no origin, of a green workspace, any head it
// has not passed on.
func tipUnchecked(w landingWorkspace, sync hub.SyncResult) bool {
	if sync.Tip == w.healthySHA {
		return false
	}
	return sync.Default == hub.SyncFastForward || w.hub != hub.KindParley && w.state == workspaces.StateGreen
}

// policyLacks names the check of Outpost's the workspace's policy no
// longer requires, as the landing reads it: on GitHub only while its weak
// policy is not accepted, on Git never; "" for none.
func policyLacks(w landingWorkspace, p hub.Policy) string {
	switch {
	case w.hub == hub.KindGit:
		return ""
	case w.hub == hub.KindGitHub && w.weak:
		return ""
	}
	return p.MissingCheck()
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
	repair := it.RepairOf != 0
	switch {
	case w.paused:
		return msgWorkspacePaused(w.name), nil
	case w.state != workspaces.StateGreen && !repair:
		return fmt.Sprintf("workspace %s is %s", w.name, w.state), nil
	}
	if policy != nil {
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
	if first != 0 && first != n && before(ctx, q, first, it) {
		return fmt.Sprintf("item %d lands first", first), nil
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
func before(ctx context.Context, q Querier, m int64, it Item) bool {
	other, err := Load(ctx, q, m)
	if err != nil {
		return false
	}
	if (other.RepairOf != 0) != (it.RepairOf != 0) {
		return other.RepairOf != 0
	}
	if other.LandingAt != it.LandingAt {
		return other.LandingAt < it.LandingAt
	}
	return other.Number < it.Number
}

// landPass attempts the landing of each workspace whose first waiting
// item is landing, in a goroutine of the workspace's own unless one runs;
// with wait it waits for them.
func (h *Handlers) landPass(ctx context.Context, wait bool) {
	rows, err := h.DB.SqlDB.QueryContext(ctx, `SELECT DISTINCT workspace_id FROM outpost_items WHERE `+waitsClause+` ORDER BY workspace_id`)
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
		if h.closed || h.landing[id] {
			h.mu.Unlock()
			continue
		}
		if h.landing == nil {
			h.landing = map[string]bool{}
		}
		h.landing[id] = true
		h.wg.Add(1)
		h.mu.Unlock()
		started++
		go func() {
			defer h.wg.Done()
			defer func() {
				h.mu.Lock()
				delete(h.landing, id)
				h.mu.Unlock()
				done <- struct{}{}
			}()
			if err := h.landWorkspace(context.WithoutCancel(ctx), id); err != nil {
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
	if check := policyLacks(w, policy); check != "" {
		return h.holdForPolicy(ctx, w, n, check)
	}
	sync, err := hb.Sync(ctx, ws.DefaultBranch)
	if err != nil {
		return fmt.Errorf("syncing %s: %w", ws.DefaultBranch, err)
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
	return h.land(ctx, ws, hb, n)
}

// setHealthy records sha as the last head the health command passed on.
func (h *Handlers) setHealthy(ctx context.Context, wsID, sha string) error {
	_, err := h.DB.SqlDB.ExecContext(ctx, `UPDATE outpost_workspaces SET healthy_sha = ? WHERE id = ?`, sha, wsID)
	return err
}

// land takes the workspace's landing for item n, unless it is a repair
// item, and lands its last version through the hub; the item then moves
// to verifying with the commit the landing made.
func (h *Handlers) land(ctx context.Context, ws workspaces.Session, hb hub.Hub, n int64) error {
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
	l := hub.Land{SHA: v.SHA, Branch: Branch(n)}
	if it.Change != nil {
		l.Change = it.Change.Number
	}
	if v.HubVersion != nil {
		l.HubVersion = *v.HubVersion
	}
	landed, err := hb.Land(ctx, l)
	if err != nil {
		return fmt.Errorf("landing item %d: %w", n, err)
	}
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if ok, err := live(ctx, tx, n); err != nil || !ok {
			return err
		}
		if err := Move(ctx, tx, n, EventLanded); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE outpost_items SET landed_sha = ? WHERE number = ?`, landed.SHA, n)
		return err
	})
	if err == nil {
		h.Wake()
	}
	return err
}

// holdForPolicy holds the green workspace w, whose policy no longer
// requires check, and asks every Admin about it on item n's behalf; a
// workspace already held or red is left as it is.
func (h *Handlers) holdForPolicy(ctx context.Context, w landingWorkspace, n int64, check string) error {
	if w.state != workspaces.StateGreen {
		return nil
	}
	return events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		return h.askPolicy(ctx, tx, w, n, check)
	})
}

// askPolicy holds the workspace w in tx and raises a policy decision to
// every Admin on item n's behalf: adopt or recheck on Parley, recheck
// alone on GitHub, whose protection Outpost does not write.
func (h *Handlers) askPolicy(ctx context.Context, tx *sql.Tx, w landingWorkspace, n int64, check string) error {
	reason := "the policy no longer requires " + check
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
// went to the other Admins with it: adopt writes Outpost's checks into the hub's policy first,
// then both recheck the workspace. On GitHub, whose recheck never holds,
// a protection that still lacks the checks without an accepted weak
// policy holds it again. A workspace still held gets a new policy
// decision.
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
	out, err := h.workspaceHandlers().Recheck(ctx, w.id)
	if err != nil {
		return h.askAgain(ctx, w, n, "the recheck failed: "+err.Error())
	}
	if out.State == workspaces.StateHeld {
		return h.askAgain(ctx, w, n, out.Reason)
	}
	if w.hub == hub.KindGitHub && out.State == workspaces.StateGreen {
		p, err := hb.Policy(ctx)
		if err != nil {
			return h.askAgain(ctx, w, n, "reading the protection failed: "+err.Error())
		}
		if check := policyLacks(w, p); check != "" {
			return h.askAgain(ctx, w, n, "the policy no longer requires "+check)
		}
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

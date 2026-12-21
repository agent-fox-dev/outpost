package workspaces

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/notify"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// MsgRecheckRaced is the refusal of a recheck whose workspace's settings
// changed while its checks ran.
const MsgRecheckRaced = "workspace changed during the recheck; recheck it again"

// SetState stores the state of the workspace id, StateGreen, StateRed or
// StateHeld, and the reason it gives for it, in tx, and records the event
// workspace.state {workspace_id, from, to, reason} when the state changes,
// notifying every member when it turns red or held; the caller commits tx
// through events.Commit. An id that names no
// workspace is ErrNotFound.
func SetState(ctx context.Context, tx *sql.Tx, id, state, reason string) error {
	if !slices.Contains([]string{StateGreen, StateRed, StateHeld}, state) {
		return fmt.Errorf("state must be %s, %s or %s, not %q", StateGreen, StateRed, StateHeld, state)
	}
	var from, name string
	err := tx.QueryRowContext(ctx, `SELECT state, name FROM outpost_workspaces WHERE id = ?`, id).Scan(&from, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE outpost_workspaces SET state = ?, state_reason = ? WHERE id = ?`, state, reason, id); err != nil {
		return err
	}
	if from == state {
		return nil
	}
	if _, err := events.Publish(ctx, tx, events.Workspace(events.WorkspaceState, id, map[string]string{
		"workspace_id": id, "from": from, "to": state, "reason": reason,
	})); err != nil {
		return err
	}
	if state == StateGreen {
		return nil
	}
	members, err := notify.Members(ctx, tx)
	if err != nil {
		return err
	}
	typ := notify.TypeWorkspaceRed
	if state == StateHeld {
		typ = notify.TypeWorkspaceHeld
	}
	return notify.Notify(ctx, tx, notify.Event{
		Type: typ, Title: fmt.Sprintf("Workspace %s is %s", name, state), Body: reason, Link: "/workspaces/" + name,
	}, members)
}

// recheck serves POST /workspaces/:ref/recheck: it runs the four checks on
// the stored workspace with its credential, never adopting a policy, and
// stores the state they give: red with the message of a failing
// reachable, default_branch or health check, held with the message of a
// failing Parley policy check, else green. When the checks pass, the work
// items are decided again from the policy, an accepted weak policy kept.
// The hub's own rules the policy check read are stored, and, when the
// checks pass, what the spec probe found. A hub or the
// engine that does not answer answers 503 and changes nothing.
func (h *Handlers) recheck(c echo.Context) error {
	ctx := c.Request().Context()
	w, err := find(ctx, h.DB.SqlDB, c.Param("ref"))
	if err != nil {
		return err
	}
	opened, err := h.hubOf(w)
	if err != nil {
		return err
	}
	hb := watchPolicy(opened)
	t := target{
		hub: hb, kind: w.Hub, defaultBranch: w.DefaultBranch, image: w.Image,
		healthCommand: w.HealthCommand, healthTimeout: time.Duration(w.HealthTimeoutS) * time.Second,
		acceptWeak: w.WeakPolicy,
	}
	items, err := runChecks(ctx, h.containers(), t)
	var spec Spec
	if err == nil {
		spec, err = probeSpec(ctx, h.containers(), t)
	}
	state, reason := StateGreen, ""
	var ce *CheckError
	switch {
	case errors.As(err, &ce):
		state, reason = StateRed, ce.Error()
		if ce.Check == CheckPolicy && w.Hub == hub.KindParley {
			state = StateHeld
		}
	case err != nil:
		return answerCheck(err)
	}
	pol, read := hb.last()

	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		if err := team.StillAdmin(c, tx, h.TeamID); err != nil {
			return err
		}
		now, err := find(ctx, tx, w.ID)
		if err != nil {
			return err
		}
		if now.HealthCommand != w.HealthCommand || now.HealthTimeoutS != w.HealthTimeoutS ||
			now.Image != w.Image || now.WeakPolicy != w.WeakPolicy {
			// The checks ran on settings that are no longer the stored
			// ones, so their state is not the workspace's.
			return echo.NewHTTPError(http.StatusConflict, MsgRecheckRaced)
		}
		if err := SetState(ctx, tx, w.ID, state, reason); err != nil {
			return err
		}
		if state == StateGreen {
			// The weak policy an Admin accepted stays accepted.
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_workspaces SET items_allowed = ?, items_reason = ? WHERE id = ?`,
				items.allowed, items.reason, w.ID); err != nil {
				return err
			}
			if err := storeSpec(ctx, tx, w.ID, spec); err != nil {
				return err
			}
		}
		if read {
			return storeHubRules(ctx, tx, w.ID, w.Hub, pol)
		}
		return nil
	})
	if err != nil {
		return err
	}
	w, err = find(ctx, h.DB.SqlDB, w.ID)
	if err != nil {
		return err
	}
	v, err := h.view(ctx, h.DB.SqlDB, w)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, v)
}

// issues serves GET /workspaces/:ref/issues: the open issues of the
// workspace's hub, pull requests left out, ordered by number. A hub
// without issues answers 409 "capability issues unavailable: <reason>"
// without being called.
func (h *Handlers) issues(c echo.Context) error {
	ctx := c.Request().Context()
	w, err := find(ctx, h.DB.SqlDB, c.Param("ref"))
	if err != nil {
		return err
	}
	hb, err := h.hubOf(w)
	if err != nil {
		return err
	}
	if capability := hb.Capabilities()[hub.CapIssues]; !capability.Available {
		return answerCapability(&hub.CapabilityError{Name: hub.CapIssues, Reason: capability.Reason})
	}
	list, err := hb.Issues(ctx)
	if errors.Is(err, hub.ErrCapability) {
		return answerCapability(err)
	}
	if err != nil {
		return answerHub(err)
	}
	if list == nil {
		list = []hub.Issue{}
	}
	return c.JSON(http.StatusOK, map[string][]hub.Issue{"issues": list})
}

// answerCapability answers a call that needs a capability the hub lacks:
// 409 "capability <name> unavailable: <reason>".
func answerCapability(err error) error {
	return echo.NewHTTPError(http.StatusConflict, err.Error())
}

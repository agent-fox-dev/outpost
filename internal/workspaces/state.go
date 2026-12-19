package workspaces

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// SetState stores the state of the workspace id, StateGreen, StateRed or
// StateHeld, and the reason it gives for it, in tx. An id that names no
// workspace is ErrNotFound.
func SetState(ctx context.Context, tx *sql.Tx, id, state, reason string) error {
	if !slices.Contains([]string{StateGreen, StateRed, StateHeld}, state) {
		return fmt.Errorf("state must be %s, %s or %s, not %q", StateGreen, StateRed, StateHeld, state)
	}
	res, err := tx.ExecContext(ctx, `UPDATE outpost_workspaces SET state = ?, state_reason = ? WHERE id = ?`, state, reason, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// recheck serves POST /workspaces/:ref/recheck: it runs the four checks on
// the stored workspace with its credential, never adopting a policy, and
// stores the state they give: red with the message of a failing
// reachable, default_branch or health check, held with the message of a
// failing Parley policy check, else green. When the checks pass, the work
// items are decided again from the policy, an accepted weak policy kept.
// The hub's own rules the policy check read are stored. A hub or the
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
	eng := h.Engine
	if eng == nil {
		eng = engine.Unavailable
	}
	items, err := runChecks(ctx, eng, target{
		hub: hb, kind: w.Hub, defaultBranch: w.DefaultBranch, image: w.Image,
		healthCommand: w.HealthCommand, healthTimeout: time.Duration(w.HealthTimeoutS) * time.Second,
		acceptWeak: w.WeakPolicy,
	})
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

	err = h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if err := team.StillAdmin(c, tx, h.TeamID); err != nil {
			return err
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
	slices.SortFunc(list, func(a, b hub.Issue) int { return cmp.Compare(a.Number, b.Number) })
	return c.JSON(http.StatusOK, map[string][]hub.Issue{"issues": list})
}

// answerCapability answers a call that needs a capability the hub lacks:
// 409 "capability <name> unavailable: <reason>".
func answerCapability(err error) error {
	return echo.NewHTTPError(http.StatusConflict, err.Error())
}

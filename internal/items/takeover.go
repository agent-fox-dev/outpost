package items

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/events"
)

// takeover serves POST /items/:n/takeover for the item's owner or an
// Admin: the item is held taken over, its running session stops, and the
// answer names its branch and where to push it, {branch, remote}.
func (h *Handlers) takeover(c echo.Context) error {
	me, err := h.callerOf(c)
	if err != nil {
		return err
	}
	it, err := h.ownerOrAdmin(c, me)
	if err != nil {
		return err
	}
	branch, remote, err := h.handOver(c.Request().Context(), it.Number, me.Username)
	if err != nil {
		return answer(err)
	}
	return c.JSON(http.StatusOK, map[string]string{"branch": branch, "remote": remote})
}

// givenBackWork counts the work of an item given back once it left
// planning, from the head of its branch on the hub: a head past the last
// version (the base before the first) with no task of the package pending
// or in progress is the next version; the same head with every task done
// has the last version gated and reviewed again, or, blocked, asks its
// owner again; anything else starts the implementer.
func givenBackWork(ctx context.Context, h *Handlers, s *session) error {
	head, err := h.fetchBranch(ctx, s)
	if err != nil {
		return err
	}
	last, err := LatestVersion(ctx, h.DB.SqlDB, s.item.Number)
	if err != nil {
		return err
	}
	from := s.item.BaseSHA
	if last != nil {
		from = last.SHA
	}
	open, err := h.openTask(ctx, s, head)
	if err != nil {
		return err
	}
	n := s.item.Number
	switch {
	case open == 0 && head != from:
		return h.recordVersion(ctx, s, head)
	case open == 0 && last != nil && last.Gate == GateBlocked:
		lines, err := h.blockingPaths(ctx, s, head)
		if err != nil {
			return err
		}
		err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
			if _, err := decisions.Create(ctx, tx, decisions.New{
				Kind: "blocked", ItemRef: Ref(n), To: s.item.OwnerID,
				Title: fmt.Sprintf("Version %d of item %d touches a blocked path", last.Number, n),
				Body:  blockedBody(lines),
			}); err != nil {
				return err
			}
			return addNotice(ctx, tx, n, fmt.Sprintf("the head is still version %d, which touches a blocked path", last.Number))
		})
		return err
	case open == 0 && last != nil:
		err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
			if ok, err := live(ctx, tx, n); err != nil || !ok {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE outpost_item_versions SET gate = ?, gate_summary = '', review = ?, review_summary = ''
				WHERE item_number = ? AND version = ?`, CheckPending, CheckPending, n, last.Number); err != nil {
				return err
			}
			if s.item.State == StateImplementing {
				if err := Move(ctx, tx, n, EventRereview); err != nil {
					return err
				}
			}
			if err := setDue(ctx, tx, n, StepGate); err != nil {
				return err
			}
			return addNotice(ctx, tx, n, fmt.Sprintf("the head is still version %d; it is gated and reviewed again", last.Number))
		})
	default:
		err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
			if ok, err := live(ctx, tx, n); err != nil || !ok {
				return err
			}
			switch s.item.State {
			case StateReady:
				err = Move(ctx, tx, n, EventImplement)
			case StateReviewing:
				err = Move(ctx, tx, n, EventRework)
			}
			if err != nil {
				return err
			}
			if err := setDue(ctx, tx, n, StepImplementer); err != nil {
				return err
			}
			what := "the head holds no new work"
			if open > 0 {
				what = msgTaskNotDone(open)
			}
			return addNotice(ctx, tx, n, what+"; the implementer starts")
		})
	}
	if err == nil {
		h.Wake()
	}
	return err
}

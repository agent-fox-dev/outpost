package delegation

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/items"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// The refusals of a reassign.
const (
	MsgOnlyAdmin   = "only an Admin can reassign"
	MsgOwnerMember = "the owner is still a member; offer it instead"
	MsgTaskRunning = "task is running"
	ActionReassign = "task.reassign"
)

// reassign gives task n, whose owner left the team, to the member named
// by to, for an Admin: refused while its owner is a member, then while a
// turn runs or a session starts. Its agent restarts on the new owner's
// account and secrets before the next turn, as after an accepted offer.
func reassign(c echo.Context, n int64, to string) error {
	db := tasks.DB(c.Request().Context())
	if db == nil {
		return errors.New("no database for the reassign")
	}
	if err := team.RequireAdminRole(c, db); err != nil {
		var he *echo.HTTPError
		if errors.As(err, &he) && he.Code == http.StatusForbidden {
			return refusal(http.StatusForbidden, MsgOnlyAdmin)
		}
		return err
	}
	ctx := c.Request().Context()
	return events.WithTx(ctx, db, func(tx *sql.Tx) error {
		var owner, state string
		var archived sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT owner_id, state, archived_at FROM outpost_tasks WHERE number = ?`, n).
			Scan(&owner, &state, &archived)
		if errors.Is(err, sql.ErrNoRows) {
			return refusal(http.StatusNotFound, tasks.MsgTaskNotFound)
		}
		if err != nil {
			return err
		}
		if archived.Valid {
			return refusal(http.StatusConflict, tasks.MsgArchived)
		}
		var isMember bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM org_members WHERE user_id = ?)`, owner).Scan(&isMember); err != nil {
			return err
		}
		if isMember {
			return refusal(http.StatusConflict, MsgOwnerMember)
		}
		if state == tasks.StateWorking || state == tasks.StateStarting {
			return refusal(http.StatusConflict, MsgTaskRunning)
		}
		receiver, err := member(ctx, tx, "", to)
		if err != nil {
			return err
		}
		if err := tasks.HandOver(ctx, tx, n, receiver.ID); err != nil {
			return err
		}
		if err := withdrawOpen(ctx, tx, KindTask, n, audit.ActorFrom(c)); err != nil {
			return err
		}
		at, _ := now(ctx)
		return audit.Record(ctx, tx, audit.Entry{
			At: at, Actor: audit.ActorFrom(c), Action: ActionReassign, SubjectKind: SubjectTask, SubjectID: strconv.FormatInt(n, 10),
			Details: map[string]any{"from": owner, "to": receiver.ID},
		})
	})
}

// withdrawOpen withdraws in tx the open offer of the work (kind and ref),
// if any, by the actor: its request is cancelled, and an item made for the
// receiver stays new with its creator.
func withdrawOpen(ctx context.Context, tx *sql.Tx, kind string, ref int64, actor audit.Actor) error {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM outpost_offers WHERE kind = ? AND ref = ? AND state = ?`, kind, ref, StateOpen).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	o, err := load(ctx, tx, id)
	if err != nil {
		return err
	}
	if _, err := decide(ctx, tx, o, StateWithdrawn, ActionOfferWithdraw, actor); err != nil {
		return err
	}
	if err := asks.Cancel(ctx, tx, o.requestID); err != nil {
		return err
	}
	return refused(ctx, tx, o)
}

func init() {
	items.OnReassign = func(ctx context.Context, tx *sql.Tx, n int64, actor audit.Actor) error {
		return withdrawOpen(ctx, tx, KindItem, n, actor)
	}
	tasks.Reassign = reassign
}

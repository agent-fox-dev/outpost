package items

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"

	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/events"
)

// The states of an item.
const (
	StateNew          = "new"
	StatePlanning     = "planning"
	StateReady        = "ready"
	StateImplementing = "implementing"
	StateReviewing    = "reviewing"
	StateLanding      = "landing"
	StateVerifying    = "verifying"
	StatePublishing   = "publishing"
	StateDone         = "done"
	StateAbandoned    = "abandoned"
)

// States are an item's states, in the order an item goes through them.
var States = []string{StateNew, StatePlanning, StateReady, StateImplementing, StateReviewing, StateLanding,
	StateVerifying, StatePublishing, StateDone, StateAbandoned}

// The holds of an item: an item held starts no session.
const (
	HoldPaused    = "paused"
	HoldTakenOver = "taken_over"
)

// The events that move an item.
const (
	EventPlan     = "plan"     // planning starts
	EventPlanned  = "planned"  // the plan decision is open
	EventApproved = "approved" // the package is active
	EventRevised  = "revised"  // a revision of the plan starts
	EventRefused  = "refused"  // the spec check refused a planner session
	EventAbandon  = "abandon"
	EventPause    = "pause"
	EventResume   = "resume"
	EventTakeOver = "take_over"
	EventGiveBack = "give_back"
	// The events of implementing and reviewing.
	EventImplement = "implement" // the implementer starts
	EventCounted   = "counted"   // a version of the item is counted
	EventRework    = "rework"    // a rework answers the findings
	EventRereview  = "rereview"  // a rework that changed nothing is reviewed again
	EventPassed    = "passed"    // both checks of the version passed
	EventAccepted  = "accepted"  // a person accepted the version over the reviewer
	// The events of landing, verifying and publishing.
	EventLanded    = "landed"    // the version landed on the default branch
	EventHealthy   = "healthy"   // the health command passed on the landed commit
	EventPublished = "published" // the default branch reached origin
	EventReverted  = "reverted"  // the landing was reverted
)

// StateError refuses a move the item's state or hold does not allow. Its
// text is "item is <state>" or "item is <hold>".
type StateError struct{ Is string }

func (e *StateError) Error() string { return "item is " + e.Is }

// ErrNotFound is the error for an item that does not exist.
var ErrNotFound = errors.New(MsgNotFound)

// final reports whether an item in the state is finished: done or
// abandoned.
func final(state string) bool { return state == StateDone || state == StateAbandoned }

// refuse is the error of a move from state with hold: the hold names an
// item that is held, the state one that is not.
func refuse(state, hold string) error {
	if hold != "" {
		return &StateError{Is: hold}
	}
	return &StateError{Is: state}
}

// Next answers the state and hold an item in state with hold moves to by
// the event, or the *StateError that refuses it:
//
//	new -plan-> planning (no hold)
//	planning -planned-> planning, -revised-> planning,
//	         -approved-> ready, -refused-> new
//	any state but done and abandoned -abandon-> abandoned, hold cleared
//	no hold -pause-> paused, paused -resume-> no hold,
//	no hold -take_over-> taken_over, taken_over -give_back-> no hold,
//	in any state but done and abandoned
//	ready -implement-> implementing (no hold)
//	ready, implementing or reviewing -counted-> reviewing
//	reviewing -rework-> implementing, implementing -rereview-> reviewing
//	reviewing -passed-> landing, -accepted-> landing
//
// A session's events keep the item's hold, as planning's do.
func Next(state, hold, event string) (string, string, error) {
	switch event {
	case EventPlan:
		if hold != "" {
			return "", "", refuse(state, hold)
		}
		if state != StateNew {
			return "", "", refuse(state, "")
		}
		return StatePlanning, hold, nil
	case EventPlanned, EventRevised, EventApproved, EventRefused:
		if state != StatePlanning {
			return "", "", refuse(state, "")
		}
		switch event {
		case EventApproved:
			return StateReady, hold, nil
		case EventRefused:
			return StateNew, hold, nil
		}
		return StatePlanning, hold, nil
	case EventAbandon:
		if final(state) {
			return "", "", refuse(state, "")
		}
		return StateAbandoned, "", nil
	case EventPause, EventTakeOver:
		if final(state) || hold != "" {
			return "", "", refuse(state, hold)
		}
		if event == EventPause {
			return state, HoldPaused, nil
		}
		return state, HoldTakenOver, nil
	case EventResume, EventGiveBack:
		want := HoldPaused
		if event == EventGiveBack {
			want = HoldTakenOver
		}
		if final(state) || hold != want {
			return "", "", refuse(state, hold)
		}
		return state, "", nil
	case EventImplement:
		if hold != "" {
			return "", "", refuse(state, hold)
		}
		if state != StateReady {
			return "", "", refuse(state, "")
		}
		return StateImplementing, hold, nil
	case EventCounted:
		if state != StateReady && state != StateImplementing && state != StateReviewing {
			return "", "", refuse(state, "")
		}
		return StateReviewing, hold, nil
	case EventRework:
		if state != StateReviewing && state != StateLanding && state != StatePlanning {
			return "", "", refuse(state, "")
		}
		return StateImplementing, hold, nil
	case EventLanded:
		if state != StateLanding {
			return "", "", refuse(state, "")
		}
		return StateVerifying, hold, nil
	case EventHealthy:
		if state != StateVerifying {
			return "", "", refuse(state, "")
		}
		return StatePublishing, hold, nil
	case EventReverted:
		if state != StateVerifying {
			return "", "", refuse(state, "")
		}
		return StatePlanning, hold, nil
	case EventPublished:
		// A done item can no longer be released, so it keeps no hold.
		if state != StatePublishing {
			return "", "", refuse(state, "")
		}
		return StateDone, "", nil
	case EventRereview:
		if state != StateImplementing {
			return "", "", refuse(state, "")
		}
		return StateReviewing, hold, nil
	case EventPassed, EventAccepted:
		if state != StateReviewing {
			return "", "", refuse(state, "")
		}
		return StateLanding, hold, nil
	}
	return "", "", fmt.Errorf("unknown item event %s", event)
}

// StateFunc is told of every move of an item: from and to are its states
// before and after the event.
type StateFunc func(ctx context.Context, n int64, from, to, event string)

// StateTxFunc is told of every move of an item inside the moving
// transaction: its writes commit or roll back with the move, and its
// error rolls the move back.
type StateTxFunc func(ctx context.Context, tx *sql.Tx, n int64, from, to, event string) error

var subscribers = struct {
	mu    sync.Mutex
	fns   []StateFunc
	txFns []StateTxFunc
}{}

// OnStateTx adds fn to the functions every move of an item calls in its
// transaction, before those OnState added.
func OnStateTx(fn StateTxFunc) {
	subscribers.mu.Lock()
	defer subscribers.mu.Unlock()
	subscribers.txFns = append(subscribers.txFns, fn)
}

// OnState adds fn to the functions every move of an item calls, in the
// order they were added.
func OnState(fn func(ctx context.Context, n int64, from, to, event string)) {
	subscribers.mu.Lock()
	defer subscribers.mu.Unlock()
	subscribers.fns = append(subscribers.fns, fn)
}

// Abandon abandons item n in tx, recording actorID ("" for Outpost
// itself) as the user who abandoned it: every abandon goes through it.
func Abandon(ctx context.Context, tx *sql.Tx, n int64, actorID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET abandoned_by = ? WHERE number = ?`, actorID, n); err != nil {
		return err
	}
	return Move(ctx, tx, n, EventAbandon)
}

// Move is the one writer of an item's state and hold: it moves item n by
// the event in tx, as Next allows, publishes item.state {number, from,
// to, hold, event}, and then calls every function OnState added. A move
// to done or abandoned sets ended_at, and an abandon also clears the step
// due. A move Next refuses is its *StateError, and changes nothing.
func Move(ctx context.Context, tx *sql.Tx, n int64, event string) error {
	var state, hold string
	err := tx.QueryRowContext(ctx, `SELECT state, hold FROM outpost_items WHERE number = ?`, n).Scan(&state, &hold)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	to, toHold, err := Next(state, hold, event)
	if err != nil {
		return err
	}
	now := format(clock.From(ctx)())
	// A move to done or abandoned is the item's end, from which the sweep
	// counts its volume's retention.
	var ended any
	if final(to) {
		ended = now
	}
	query := `UPDATE outpost_items SET state = ?, hold = ?, updated_at = ?, ended_at = COALESCE(?, ended_at) WHERE number = ?`
	if event == EventAbandon {
		query = `UPDATE outpost_items SET state = ?, hold = ?, updated_at = ?, ended_at = COALESCE(?, ended_at), step_due = '' WHERE number = ?`
	}
	if _, err := tx.ExecContext(ctx, query, to, toHold, now, ended, n); err != nil {
		return err
	}
	if err := landingMoved(ctx, tx, n, state, to, now); err != nil {
		return err
	}
	var held any
	if toHold != "" {
		held = toHold
	}
	if _, err := events.Publish(ctx, tx, events.Event{Type: EventTypeState, Data: marshal(map[string]any{
		"number": n, "from": state, "to": to, "hold": held, "event": event,
	})}); err != nil {
		return err
	}
	subscribers.mu.Lock()
	fns := append([]StateFunc(nil), subscribers.fns...)
	txFns := append([]StateTxFunc(nil), subscribers.txFns...)
	subscribers.mu.Unlock()
	for _, fn := range txFns {
		if err := fn(ctx, tx, n, state, to, event); err != nil {
			return err
		}
	}
	for _, fn := range fns {
		fn(ctx, n, state, to, event)
	}
	return nil
}

// landingMoved keeps the landing's columns in step with a move of item n
// from one state to another: a move into landing stamps landing_at, which
// orders the landings; a move to done, implementing, planning or
// abandoned releases the workspace's landing the item held; and a repair
// item abandoned, by whatever path, makes the landing of the verifying
// item it repairs due to be reverted.
func landingMoved(ctx context.Context, tx *sql.Tx, n int64, from, to, now string) error {
	if to == StateLanding && from != StateLanding {
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET landing_at = ? WHERE number = ?`, now, n); err != nil {
			return err
		}
	}
	if to == StateAbandoned {
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET revert_due = 1 WHERE state = ? AND reverted_at IS NULL
			AND number = (SELECT repair_of FROM outpost_items WHERE number = ?)`, StateVerifying, n); err != nil {
			return err
		}
	}
	switch to {
	case StateDone, StateImplementing, StatePlanning, StateAbandoned:
		_, err := tx.ExecContext(ctx, `UPDATE outpost_workspaces SET landing_item = NULL WHERE landing_item = ?`, n)
		return err
	}
	return nil
}

// The types of the items' events, which every member sees.
const (
	EventTypeCreated    = "item.created"
	EventTypeState      = "item.state"
	EventTypeReassigned = "item.reassigned"
)

func init() {
	events.RegisterVisibility("item.", func(context.Context, *apikit.DB, string, events.Event) bool { return true })
}

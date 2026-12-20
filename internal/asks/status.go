package asks

import (
	"cmp"
	"context"
	"log/slog"
	"slices"

	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// The statuses of a task for a viewer.
const (
	StatusFinished = "Finished"
	StatusFailed   = "Failed"
	StatusNeedsYou = "Needs you"
	StatusQueued   = "Queued"
	StatusWorking  = "Working"
	StatusIdle     = "Idle"
	waitingOn      = "Waiting on "
)

// Status is a task's status for the viewer, from its state, the member
// holding it and its asks, of which only the open ones count, by this
// precedence: Finished when archived, Failed when failed, for a held task
// Needs you for its holder and Waiting on <holder> for anyone else, Needs
// you when an open ask is addressed to the viewer, Waiting on <username>
// when the oldest open ask (by creation, then id) is addressed to someone
// else, Queued when queued, Working when starting or working, else Idle.
func Status(state string, heldBy tasks.UserRef, all []Ask, viewerID string) string {
	switch state {
	case tasks.StateArchived:
		return StatusFinished
	case tasks.StateFailed:
		return StatusFailed
	case tasks.StateHeld:
		if heldBy.ID == viewerID {
			return StatusNeedsYou
		}
		return waitingOn + heldBy.Username
	}
	var open []Ask
	for _, a := range all {
		if a.State == StateOpen {
			open = append(open, a)
		}
	}
	if slices.ContainsFunc(open, func(a Ask) bool { return a.ToID == viewerID }) {
		return StatusNeedsYou
	}
	if len(open) > 0 {
		return waitingOn + slices.MinFunc(open, byCreation).ToUsername
	}
	switch state {
	case tasks.StateQueued:
		return StatusQueued
	case tasks.StateStarting, tasks.StateWorking:
		return StatusWorking
	}
	return StatusIdle
}

// byCreation orders asks oldest first, then by id.
func byCreation(a, b Ask) int {
	return cmp.Or(cmp.Compare(a.CreatedAt, b.CreatedAt), cmp.Compare(a.ID, b.ID))
}

// taskStatus is the status hook of the task views: task n's open asks
// read from q.
func taskStatus(ctx context.Context, q tasks.Querier, n int64, state, viewerID string) string {
	open, err := query(ctx, q, ` WHERE a.task_number = ? AND a.state = ?`, n, StateOpen)
	if err != nil {
		slog.Warn("reading the asks of a task for its status", "task", n, "error", err)
	}
	var heldBy tasks.UserRef
	if state == tasks.StateHeld {
		if err := q.QueryRowContext(ctx, `SELECT t.held_by, COALESCE(u.username, '') FROM outpost_tasks t
			LEFT JOIN users u ON u.id = t.held_by WHERE t.number = ?`, n).Scan(&heldBy.ID, &heldBy.Username); err != nil {
			slog.Warn("reading the holder of a task for its status", "task", n, "error", err)
		}
	}
	return Status(state, heldBy, open, viewerID)
}

// query reads the asks the where clause selects, oldest first.
func query(ctx context.Context, q Querier, where string, args ...any) ([]Ask, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+askColumns+askFrom+where+` ORDER BY a.created_at, a.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Ask{}
	for rows.Next() {
		a, err := scanAsk(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

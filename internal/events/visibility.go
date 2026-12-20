package events

import (
	"context"
	"strings"
	"sync"

	"github.com/txsvc/apikit"
)

// VisibilityFunc decides whether the user, a member of the team, may see
// the event.
type VisibilityFunc func(ctx context.Context, db *apikit.DB, userID string, e Event) bool

var (
	visibilityMu sync.RWMutex
	visibility   = map[string]VisibilityFunc{}
)

// TaskAccessFunc reports whether the member may see task n.
type TaskAccessFunc func(ctx context.Context, userID string, n int64) bool

var (
	taskAccessMu sync.RWMutex
	taskAccess   TaskAccessFunc
)

// SetTaskAccess makes fn decide who besides its owner may see a task: its
// events, and a stream of them (?task=<n>). The tasks package sets it from
// init, so that this package imports none of it.
func SetTaskAccess(fn TaskAccessFunc) {
	taskAccessMu.Lock()
	defer taskAccessMu.Unlock()
	taskAccess = fn
}

// mayAccessTask reports whether the member, who is not its owner, may see
// task n.
func mayAccessTask(ctx context.Context, userID string, n int64) bool {
	taskAccessMu.RLock()
	fn := taskAccess
	taskAccessMu.RUnlock()
	return fn != nil && userID != "" && fn(ctx, userID, n)
}

func init() {
	// A task's events are its owner's and those of every member the task
	// is shared with; a workspace's every member's.
	RegisterVisibility("task.", func(ctx context.Context, _ *apikit.DB, userID string, e Event) bool {
		if e.OwnerID != "" && e.OwnerID == userID {
			return true
		}
		return e.TaskNumber != nil && mayAccessTask(ctx, userID, *e.TaskNumber)
	})
	RegisterVisibility("workspace.", func(context.Context, *apikit.DB, string, Event) bool { return true })
}

// RegisterVisibility makes fn decide the visibility of the events whose
// type starts with typePrefix, and returns the function it replaced, nil
// for a new prefix. An event is decided by the function of its longest
// registered prefix; an event no prefix matches is visible to nobody.
func RegisterVisibility(typePrefix string, fn VisibilityFunc) VisibilityFunc {
	visibilityMu.Lock()
	defer visibilityMu.Unlock()
	prev := visibility[typePrefix]
	if fn == nil {
		delete(visibility, typePrefix)
	} else {
		visibility[typePrefix] = fn
	}
	return prev
}

// visibleTo reports whether the user may see e.
func visibleTo(ctx context.Context, db *apikit.DB, userID string, e Event) bool {
	visibilityMu.RLock()
	var best string
	var fn VisibilityFunc
	for prefix, f := range visibility {
		if strings.HasPrefix(e.Type, prefix) && len(prefix) >= len(best) {
			best, fn = prefix, f
		}
	}
	visibilityMu.RUnlock()
	return fn != nil && fn(ctx, db, userID, e)
}

// readPage is how many events a read takes from the table at once.
const readPage = 500

// Visible answers the events after the id the user may see, in id order,
// at most limit of them.
func Visible(ctx context.Context, db *apikit.DB, userID string, after int64, limit int) ([]Event, error) {
	evs, _, err := visibleWhere(ctx, db, userID, after, limit, func(Event) bool { return true })
	return evs, err
}

// visibleWhere answers the events after the id the user may see and keep
// accepts, in id order, at most limit of them.
func visibleWhere(ctx context.Context, db *apikit.DB, userID string, after int64, limit int, keep func(Event) bool) ([]Event, int64, error) {
	var out []Event
	for len(out) < limit {
		evs, err := page(ctx, db.SqlDB, after, readPage)
		if err != nil {
			return nil, 0, err
		}
		for _, e := range evs {
			after = e.ID
			if keep(e) && visibleTo(ctx, db, userID, e) {
				out = append(out, e)
				if len(out) == limit {
					break
				}
			}
		}
		if len(evs) < readPage {
			break
		}
	}
	return out, after, nil
}

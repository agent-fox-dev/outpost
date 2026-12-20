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

func init() {
	// A task's events are its owner's; a workspace's every member's.
	RegisterVisibility("task.", func(_ context.Context, _ *apikit.DB, userID string, e Event) bool {
		return e.OwnerID != "" && e.OwnerID == userID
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

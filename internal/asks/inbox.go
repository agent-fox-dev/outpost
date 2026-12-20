package asks

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/team"
)

// The inbox's own sections.
const (
	SectionNeedsYou  = "needs_you"
	SectionWaitingOn = "waiting_on"
)

// InboxSection answers a section of the member's inbox.
type InboxSection func(ctx context.Context, userID string) (any, error)

var sections = struct {
	mu sync.Mutex
	m  map[string]InboxSection
}{m: map[string]InboxSection{}}

// RegisterInboxSection adds the section to every member's inbox under its
// name, and answers the function that takes it away. A name taken, or one
// of the inbox's own, is refused with "inbox section <name> exists".
func RegisterInboxSection(name string, fn func(ctx context.Context, userID string) (any, error)) (unregister func(), err error) {
	sections.mu.Lock()
	defer sections.mu.Unlock()
	if _, taken := sections.m[name]; taken || name == SectionNeedsYou || name == SectionWaitingOn {
		return nil, fmt.Errorf("inbox section %s exists", name)
	}
	sections.m[name] = fn
	return func() {
		sections.mu.Lock()
		defer sections.mu.Unlock()
		delete(sections.m, name)
	}, nil
}

// inboxAsk is an ask as the inbox lists it.
type inboxAsk struct {
	Type       string   `json:"type"`
	ID         string   `json:"id"`
	TaskNumber *int64   `json:"task_number"`
	ItemRef    *string  `json:"item_ref"`
	Kind       string   `json:"kind"`
	Text       string   `json:"text"`
	Options    []string `json:"options"`
	To         Person   `json:"to"`
	CreatedAt  string   `json:"created_at"`
}

func inboxView(all []Ask) []inboxAsk {
	out := []inboxAsk{}
	for _, a := range all {
		v := inboxAsk{Type: a.Type, ID: a.ID, Kind: a.Kind, Text: a.Text, Options: a.Options,
			To: Person{ID: a.ToID, Username: a.ToUsername}, CreatedAt: a.CreatedAt}
		if a.TaskNumber != 0 {
			v.TaskNumber = &a.TaskNumber
		} else {
			v.ItemRef = &a.ItemRef
		}
		out = append(out, v)
	}
	return out
}

// inbox serves GET /me/inbox: needs_you, the open asks addressed to the
// caller, and waiting_on, the open asks of the caller's tasks addressed to
// others, both oldest first and neither of an archived task, then every registered section. A section
// that fails answers 500, logged.
func (h *Handlers) inbox(c echo.Context) error {
	if err := apikit.RequirePermission(c, "tasks", "read"); err != nil {
		return err
	}
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	needs, err := query(ctx, h.DB.SqlDB, ` WHERE a.state = ? AND a.to_id = ? AND NOT EXISTS
		(SELECT 1 FROM outpost_tasks x WHERE x.number = a.task_number AND x.archived_at IS NOT NULL)`, StateOpen, me)
	if err != nil {
		return err
	}
	waiting, err := query(ctx, h.DB.SqlDB, ` JOIN outpost_tasks t ON t.number = a.task_number
		WHERE a.state = ? AND t.owner_id = ? AND a.to_id <> ? AND t.archived_at IS NULL`, StateOpen, me, me)
	if err != nil {
		return err
	}
	out := map[string]any{SectionNeedsYou: inboxView(needs), SectionWaitingOn: inboxView(waiting)}
	sections.mu.Lock()
	names := make([]string, 0, len(sections.m))
	fns := map[string]InboxSection{}
	for name, fn := range sections.m {
		names = append(names, name)
		fns[name] = fn
	}
	sections.mu.Unlock()
	slices.Sort(names)
	for _, name := range names {
		v, err := fns[name](ctx, me)
		if err != nil {
			h.logger().Error(fmt.Sprintf("inbox section %s: %v", name, err))
			return echo.NewHTTPError(http.StatusInternalServerError, "inbox section "+name+" failed")
		}
		out[name] = v
	}
	return c.JSON(http.StatusOK, out)
}

package events

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/sessions"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// KeepaliveEvery is how often an idle stream sends a comment line.
const KeepaliveEvery = 15 * time.Second

// MaxBehind is how many events a stream may fall behind before it is
// closed.
const MaxBehind = 1000

// watchEvery is how often a stream's watcher counts how far behind it is.
const watchEvery = 100 * time.Millisecond

// Messages of the stream's refusals.
const (
	MsgTaskNotFound = "task not found"
	MsgBadAfter     = "after must be an event id"
)

// Filter narrows a stream: to one task's events when Task is not 0, and
// to no task event, nor any event RequireTasksRead names, when TaskEvents
// is false.
type Filter struct {
	Task       int64
	TaskEvents bool
}

// keeps reports whether the filter lets the event through.
func (f Filter) keeps(e Event) bool {
	if e.TaskNumber == nil {
		return f.Task == 0 && (f.TaskEvents || !needsTasksRead(e.Type))
	}
	return f.TaskEvents && (f.Task == 0 || *e.TaskNumber == f.Task)
}

var (
	tasksReadMu sync.RWMutex
	tasksRead   []string
)

// RequireTasksRead makes the events whose type starts with typePrefix
// need tasks:read on a stream, as a task's events do, though they carry
// no task number.
func RequireTasksRead(typePrefix string) {
	tasksReadMu.Lock()
	defer tasksReadMu.Unlock()
	tasksRead = append(tasksRead, typePrefix)
}

// needsTasksRead reports whether a stream sends an event of the type only
// to a credential with tasks:read.
func needsTasksRead(typ string) bool {
	tasksReadMu.RLock()
	defer tasksReadMu.RUnlock()
	return slices.ContainsFunc(tasksRead, func(p string) bool { return strings.HasPrefix(typ, p) })
}

// CountVisible counts the events after the id the user may see and the
// filter keeps, at most limit.
func CountVisible(ctx context.Context, db *apikit.DB, userID string, after int64, f Filter, limit int) (int, error) {
	evs, _, err := visibleWhere(ctx, db, userID, after, limit, f.keeps)
	return len(evs), err
}

// Handler serves GET /events: the events the caller may see, replayed from
// an id, then followed as they are committed.
type Handler struct {
	DB     *apikit.DB
	TeamID string
	// Keepalive is how often an idle stream sends `: keepalive`; zero
	// means KeepaliveEvery.
	Keepalive time.Duration
}

// Register mounts GET /events on the API group, behind membership.
func (h *Handler) Register(api *echo.Group) {
	api.GET("/events", h.serve, team.RequireMember(h.DB.SqlDB, h.TeamID))
}

// Close ends every stream the handler serves; the server calls it before
// it drains its connections, which an open stream would hold.
func (h *Handler) Close() { endStreams(func(s *stream) bool { return s.handler == h }) }

// CursorsOf answers the id of the last event written to each open stream
// of the user.
func CursorsOf(userID string) []int64 {
	streamsMu.Lock()
	defer streamsMu.Unlock()
	var out []int64
	for s := range streams {
		if s.userID == userID {
			out = append(out, s.last.Load())
		}
	}
	return out
}

// CloseStreams ends every open stream of every handler.
func CloseStreams() { endStreams(func(*stream) bool { return true }) }

// stream is one open stream.
type stream struct {
	handler *Handler
	userID  string
	filter  Filter
	// last is the id of the last event written and flushed; live is set
	// once the stream has written every event its replay found.
	last   atomic.Int64
	live   atomic.Bool
	cancel context.CancelFunc
	rc     *http.ResponseController
	once   sync.Once
}

var (
	streamsMu sync.Mutex
	streams   = map[*stream]struct{}{}
)

// end ends the stream: a write blocked on the client returns at once.
func (s *stream) end() {
	s.once.Do(func() {
		_ = s.rc.SetWriteDeadline(time.Now())
		s.cancel()
	})
}

func endStreams(which func(*stream) bool) {
	streamsMu.Lock()
	var list []*stream
	for s := range streams {
		if which(s) {
			list = append(list, s)
		}
	}
	streamsMu.Unlock()
	for _, s := range list {
		s.end()
	}
}

func (h *Handler) keepalive() time.Duration {
	if h.Keepalive > 0 {
		return h.Keepalive
	}
	return KeepaliveEvery
}

func (h *Handler) serve(c echo.Context) error {
	ctx := c.Request().Context()
	if err := apikit.RequirePermission(c, "team", "read"); err != nil {
		return err
	}
	var userID string
	if info := apikit.GetAuthInfo(c); info != nil {
		userID = info.UserID
	}
	f := Filter{TaskEvents: apikit.RequirePermission(c, "tasks", "read") == nil}
	if q := c.QueryParam("task"); q != "" {
		if err := apikit.RequirePermission(c, "tasks", "read"); err != nil {
			return err
		}
		n, err := strconv.ParseInt(q, 10, 64)
		if err != nil || n < 1 {
			return echo.NewHTTPError(http.StatusNotFound, MsgTaskNotFound)
		}
		var owner string
		err = h.DB.SqlDB.QueryRowContext(ctx, `SELECT owner_id FROM outpost_tasks WHERE number = ?`, n).Scan(&owner)
		if err == sql.ErrNoRows || (err == nil && owner != userID && !mayAccessTask(ctx, userID, n)) {
			return echo.NewHTTPError(http.StatusNotFound, MsgTaskNotFound)
		}
		if err != nil {
			return err
		}
		f.Task = n
	}
	after, err := h.startAt(c)
	if err != nil {
		return err
	}
	if f.Task != 0 {
		// An open stream of a task keeps it awake while it is a person's.
		_, session := sessions.TaskOf(c)
		defer taskStreamOpened(ctx, userID, f.Task, session)()
	}

	w := c.Response()
	w.Header().Set(echo.HeaderContentType, "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	// A stream that starts at the newest event tells the client where, in
	// a block with an id and no data, which no client dispatches: one the
	// server ends before it sent an event resumes from there.
	if c.Request().Header.Get("Last-Event-ID") == "" && c.QueryParam("after") == "" {
		if _, err := fmt.Fprintf(w, "id: %d\n\n", after); err != nil {
			return nil
		}
	}
	w.Flush()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := &stream{handler: h, userID: userID, filter: f, cancel: cancel, rc: http.NewResponseController(w)}
	s.last.Store(after)
	streamsMu.Lock()
	streams[s] = struct{}{}
	streamsMu.Unlock()
	defer func() {
		streamsMu.Lock()
		delete(streams, s)
		streamsMu.Unlock()
	}()
	go h.watch(ctx, s)

	every := h.keepalive()
	timer := time.NewTimer(every)
	defer timer.Stop()
	last := after
	for first := true; ; first = false {
		// Taken before the read, so a commit after it is not missed.
		changed := Changed()
		evs, read, err := visibleWhere(ctx, h.DB, userID, last, readPage, f.keeps)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("reading the events of a stream", "user", userID, "error", err)
			}
			return nil
		}
		if first {
			// A prune between startAt and this read may have deleted
			// events the client is owed: end the stream before it sends
			// anything, and its reconnection is answered 410.
			if pruned, err := PrunedThrough(ctx, h.DB); err != nil || after < pruned {
				return nil
			}
		}
		for _, e := range evs {
			if err := writeEvent(w, e); err != nil || ctx.Err() != nil {
				return nil
			}
			s.last.Store(e.ID)
		}
		// The cursor passes the events read and not sent too, so they are
		// neither read again nor counted as owed.
		last = read
		s.last.Store(last)
		if len(evs) > 0 {
			timer.Reset(every)
		}
		if len(evs) == readPage {
			continue
		}
		s.live.Store(true)
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		case <-timer.C:
			if _, err := w.Write([]byte(": keepalive\n\n")); err != nil {
				return nil
			}
			w.Flush()
			timer.Reset(every)
		}
	}
}

// startAt reads the id the stream starts after: Last-Event-ID, else the
// query's after, else the newest id issued, the greater of the highest
// stored id and the highest pruned one.
func (h *Handler) startAt(c echo.Context) (int64, error) {
	ctx := c.Request().Context()
	pruned, err := PrunedThrough(ctx, h.DB)
	if err != nil {
		return 0, err
	}
	var stored sql.NullInt64
	if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT MAX(id) FROM outpost_events`).Scan(&stored); err != nil {
		return 0, err
	}
	issued := max(stored.Int64, pruned)
	raw := c.Request().Header.Get("Last-Event-ID")
	if raw == "" {
		raw = c.QueryParam("after")
	}
	if raw == "" {
		return issued, nil
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	switch {
	case err != nil || id < 0:
		return 0, echo.NewHTTPError(http.StatusBadRequest, MsgBadAfter)
	case id < pruned:
		return 0, echo.NewHTTPError(http.StatusGone, fmt.Sprintf("event %d is older than 7 days; reload", id))
	case id > issued:
		return 0, echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("unknown event id %d", id))
	}
	return id, nil
}

// writeEvent writes e as one server-sent event and flushes it.
func writeEvent(w *echo.Response, e Event) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.ID, e.Type, data); err != nil {
		return err
	}
	w.Flush()
	return nil
}

// watch ends the stream once it has caught up with its replay and then
// fallen more than MaxBehind events behind the newest event it would send.
func (h *Handler) watch(ctx context.Context, s *stream) {
	t := time.NewTicker(watchEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if !s.live.Load() {
			continue
		}
		last := s.last.Load()
		var newest sql.NullInt64
		if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT MAX(id) FROM outpost_events`).Scan(&newest); err != nil {
			continue
		}
		if newest.Int64-last <= MaxBehind {
			continue
		}
		if n, err := CountVisible(ctx, h.DB, s.userID, last, s.filter, MaxBehind+1); err == nil && n > MaxBehind {
			s.end()
			return
		}
	}
}

package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/sessions"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// PreviewTTL is how long a preview ticket is valid.
const PreviewTTL = 8 * time.Hour

// PreviewWait is the default of Options.PreviewWait: how long a preview
// request waits for its port to answer, the task woken when asleep,
// before 502.
const PreviewWait = 30 * time.Second

// MsgPreviewNotFound answers a request under /p/ whose ticket is unknown,
// expired, of an archived task, of a user who may no longer open the
// task, or not a preview ticket.
const MsgPreviewNotFound = "preview not found"

// MsgPreviewAsleep ends a Watcher's preview of a task that is not awake,
// which a Watcher's preview does not wake.
const MsgPreviewAsleep = "task is not awake"

// MsgSessionTicket refuses a preview or terminal to a session token: they
// are opened by people, and a request through one holds the task awake.
const MsgSessionTicket = "a session token cannot open previews or terminals"

// msgNotAService refuses a preview of a port no service declares.
func msgNotAService(port int) string {
	return fmt.Sprintf("port %d is not a service of this task", port)
}

// openPreview serves POST /tasks/:n/previews {port} for the task's owner:
// a preview ticket of the port of a service the task's last start
// declared, valid PreviewTTL, answered as {url: "/p/<ticket>/", port,
// expires_at}. An asleep task is not woken: its stored services answer.
func (h *Handlers) openPreview(c echo.Context) error {
	if _, session := sessions.TaskOf(c); session {
		return echo.NewHTTPError(http.StatusForbidden, MsgSessionTicket)
	}
	t, err := h.at(c, RoleWatcher)
	if err != nil {
		return err
	}
	fields, err := team.ReadObject(c)
	if err != nil {
		return err
	}
	var port int
	raw, ok := fields["port"]
	if !ok || json.Unmarshal(raw, &port) != nil {
		return bad("port must be a number")
	}
	if t.archivedAt.Valid {
		return echo.NewHTTPError(http.StatusConflict, MsgArchived)
	}
	declared := false
	for _, s := range t.storedServices() {
		declared = declared || (s.Port != 0 && s.Port == port)
	}
	if !declared {
		return bad(msgNotAService(port))
	}
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	tk, expires, err := h.Runner.mintTicket(ctx, TicketPreview, t.number, me, port, PreviewTTL)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusCreated, map[string]any{"url": "/p/" + tk + "/", "port": port, "expires_at": format(expires)})
}

// PreviewCSP is the Content-Security-Policy of every answer under /p/: a
// sandbox without allow-same-origin, so that a preview, served from
// Outpost's own origin, cannot reach the web UI's key in localStorage.
const PreviewCSP = "sandbox allow-scripts allow-forms allow-popups"

// RegisterPreviews mounts /p/<ticket>/..., outside the API and without a
// credential: the ticket is the credential.
func (h *Handlers) RegisterPreviews(e *echo.Echo) {
	e.Any("/p/:ticket", h.servePreview)
	e.Any("/p/:ticket/*", h.servePreview)
}

// servePreview proxies a request under /p/<ticket>/ to the ticket's port
// in its task's container. The ticket must be a valid preview ticket of a
// task that is not archived, whose owner is still its user and a member
// of the team; anything else answers 404 MsgPreviewNotFound. The request
// holds the task awake, counting as a client action, and wakes an asleep
// task; a port that does not answer within PreviewWait answers 502
// "preview unreachable: <reason>".
func (h *Handlers) servePreview(c echo.Context) error {
	// Every answer under /p/ runs in an opaque origin, whatever the
	// service says: a preview reads none of the web UI's storage.
	c.Response().Header().Set("Content-Security-Policy", PreviewCSP)
	ctx := c.Request().Context()
	raw := c.Param("ticket")
	tk, err := h.Runner.findTicket(ctx, raw, TicketPreview)
	if errors.Is(err, errNoTicket) {
		return apikit.WriteAPIError(c, http.StatusNotFound, MsgPreviewNotFound)
	}
	if err != nil {
		return err
	}
	t, err := loadTask(ctx, h.DB.SqlDB, tk.task)
	if errors.Is(err, errNoTask) {
		return apikit.WriteAPIError(c, http.StatusNotFound, MsgPreviewNotFound)
	}
	if err != nil {
		return err
	}
	member, err := team.IsMember(ctx, h.DB.SqlDB, h.TeamID, tk.userID)
	if err != nil {
		return err
	}
	// The ticket holds while its member may open previews of the task.
	role, err := Role(ctx, h.DB.SqlDB, t.number, tk.userID)
	if err != nil {
		return err
	}
	if t.archivedAt.Valid || role < RoleWatcher || !member {
		return apikit.WriteAPIError(c, http.StatusNotFound, MsgPreviewNotFound)
	}

	if role == RoleWatcher {
		// A Watcher's preview neither holds the task awake nor wakes it,
		// so a forgotten tab cannot keep it from sleeping.
		if t.state == StateAsleep || t.state == StateHeld {
			return apikit.WriteAPIError(c, http.StatusBadGateway, "preview unreachable: "+MsgPreviewAsleep)
		}
	} else {
		// The hold comes first, then the wake: a task the sleep check is
		// putting to sleep meanwhile is asleep once Wake has its lock.
		release := h.Runner.Hold(t.number)
		defer release()
		if err := h.Runner.Wake(ctx, t.number, "a preview"); err != nil {
			return apikit.WriteAPIError(c, http.StatusBadGateway, "preview unreachable: "+err.Error())
		}
	}
	addr, err := h.Runner.reach(ctx, t.number, tk.port, h.Runner.opts.PreviewWait)
	if err != nil {
		return apikit.WriteAPIError(c, http.StatusBadGateway, "preview unreachable: "+err.Error())
	}
	rest := strings.TrimPrefix(c.Request().URL.EscapedPath(), "/p/"+raw)
	if rest == "" {
		rest = "/"
	}
	target, err := url.Parse(rest)
	if err != nil {
		return apikit.WriteAPIError(c, http.StatusNotFound, MsgPreviewNotFound)
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = "http", addr
			pr.Out.URL.Path, pr.Out.URL.RawPath = target.Path, target.RawPath
			pr.Out.Host = addr
			// Outpost's own credentials stay with Outpost.
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Cookie")
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Content-Security-Policy")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			_ = apikit.WriteAPIError(c, http.StatusBadGateway, "preview unreachable: "+err.Error())
		},
	}
	proxy.ServeHTTP(c.Response(), c.Request())
	return nil
}

// reach waits, up to wait, until task n is awake in a container whose
// port accepts a connection, and answers that address; after wait, the
// last reason it could not.
func (r *Runner) reach(ctx context.Context, n int64, port int, wait time.Duration) (string, error) {
	deadline := time.Now().Add(wait)
	for {
		var last error
		t, err := loadTask(ctx, r.db, n)
		switch {
		case err != nil:
			last = err
		case t.containerID == "" || (t.state != StateIdle && t.state != StateWorking):
			last = fmt.Errorf("task %d is %s", n, t.state)
		default:
			if last = r.dial(ctx, t.containerID, port); last == nil {
				return r.engine().Address(ctx, t.containerID, port)
			}
		}
		if !time.Now().Before(deadline) {
			return "", last
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

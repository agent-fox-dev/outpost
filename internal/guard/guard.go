package guard

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/intercept"
	"github.com/agent-fox-dev/outpost/internal/sessions"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// The guard routes' messages.
const (
	MsgOnlySession    = "only a session may ask the guard"
	MsgNoToolName     = "tool_name is required"
	MsgActionNotFound = "guarded action not found"
	MsgBadWait        = "wait must be 0 to 60"
)

// The states of a guarded action.
const (
	StateHeld    = "held"
	StateAsked   = "asked"
	StateAllowed = "allowed"
	StateRefused = "refused"
)

// Who allowed an action at once.
const (
	ByMode  = "mode"
	ByRules = "rules"
)

// PrePushTool is the tool name of the pre-push hook's call.
const PrePushTool = "git-pre-push"

// timeLayout is how the actions' times are written.
const timeLayout = "2006-01-02T15:04:05.000Z"

// maxWait is the longest a poll waits.
const maxWait = 60 * time.Second

// pollEvery is how often a waiting poll reads its action again.
const pollEvery = 50 * time.Millisecond

// defaultHosts are allowed to every task: the agents' own APIs.
var defaultHosts = []string{"api.anthropic.com", "api.openai.com"}

// Execer reads and writes with a *sql.DB or a *sql.Tx.
type Execer interface {
	Querier
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// ErrNotUndecided is Decide's error for an action that does not exist or
// was decided already.
var ErrNotUndecided = errors.New("no undecided guarded action")

// Decide decides the undecided action id: allowed or refused, by the
// mode, the rules, the reviewer or a member's username, for the reason
// given. It is the one function that decides an action.
func Decide(ctx context.Context, q Execer, id string, allow bool, by, reason string) error {
	state := StateRefused
	if allow {
		state = StateAllowed
	}
	res, err := q.ExecContext(ctx, `UPDATE outpost_guard_actions SET state = ?, by = ?, reason = ?, decided_at = ?
		WHERE id = ? AND state IN ('held', 'asked')`, state, by, reason, time.Now().UTC().Format(timeLayout), id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%w: %s", ErrNotUndecided, id)
	}
	return nil
}

// Verdict is the guard routes' answer about an action.
type Verdict struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	State  string `json:"state"`
	By     string `json:"by"`
	Reason string `json:"reason"`
}

// Handlers serves the guard's routes.
type Handlers struct {
	DB *sql.DB
	// SessionURL is the URL sessions reach the server at, whose host
	// every task may reach.
	SessionURL func() string
	// Now is the time actions are stamped with; nil is time.Now.
	Now func() time.Time
	// Reviewer reviews each action held; nil leaves it held.
	Reviewer *Reviewer
}

func (h *Handlers) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// Register mounts POST /tasks/:n/guard and GET /tasks/:n/guard/:id.
func (h *Handlers) Register(api *echo.Group) {
	api.POST("/tasks/:n/guard", h.ask)
	api.GET("/tasks/:n/guard/:id", h.poll)
}

// sessionTask is the task of the session token that called, else 403.
func sessionTask(c echo.Context) (int64, error) {
	n, ok := sessions.TaskOf(c)
	if !ok {
		return 0, echo.NewHTTPError(http.StatusForbidden, MsgOnlySession)
	}
	return n, nil
}

// ask serves POST /tasks/:n/guard: the hook's tool call is classified and
// allowed at once in a full turn or when it is not risky; a pre-push
// check is allowed at once when the turn's allowed git push covers it;
// any other risky call is held, a network call reusing the undecided
// action of its host.
func (h *Handlers) ask(c echo.Context) error {
	n, err := sessionTask(c)
	if err != nil {
		return err
	}
	fields, err := team.ReadObject(c)
	if err != nil {
		return err
	}
	var call Call
	if raw, ok := fields["tool_name"]; !ok || json.Unmarshal(raw, &call.ToolName) != nil || call.ToolName == "" {
		return echo.NewHTTPError(http.StatusBadRequest, MsgNoToolName)
	}
	call.ToolInput = fields["tool_input"]
	ctx := c.Request().Context()
	cctx, err := h.context(ctx, n)
	if err != nil {
		return err
	}
	action := Classify(call, cctx)
	turn, mode, err := h.modeOf(ctx, n)
	if err != nil {
		return err
	}
	switch {
	case mode == "full":
		return c.JSON(http.StatusCreated, Verdict{ID: uuid.NewString(), Kind: action.Kind, State: StateAllowed, By: ByMode})
	case action.Kind == KindNone:
		return c.JSON(http.StatusCreated, Verdict{ID: uuid.NewString(), Kind: KindNone, State: StateAllowed, By: ByRules})
	}
	v, fresh, err := h.hold(ctx, n, turn, cctx, call, action)
	if err != nil {
		return err
	}
	if fresh && h.Reviewer != nil {
		go h.Reviewer.Review(context.WithoutCancel(ctx), v.ID)
	}
	return c.JSON(http.StatusCreated, v)
}

// modeOf is task n's turn and the mode it runs in: the turn's, else the
// task's before its first turn.
func (h *Handlers) modeOf(ctx context.Context, n int64) (int64, string, error) {
	turn, mode, err := TurnOf(ctx, h.DB, n)
	if err != nil {
		return 0, "", err
	}
	if mode == "" {
		if err := h.DB.QueryRowContext(ctx, `SELECT mode FROM outpost_tasks WHERE number = ?`, n).Scan(&mode); err != nil {
			return 0, "", err
		}
	}
	return turn, mode, nil
}

// hold stores the risky action, or answers the one it is covered by;
// fresh is set for an action it stored. cctx is what the action's call
// was classified against.
func (h *Handlers) hold(ctx context.Context, n, turn int64, cctx Context, call Call, action Action) (v Verdict, fresh bool, err error) {
	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		return Verdict{}, false, err
	}
	defer tx.Rollback()
	if call.ToolName == PrePushTool && action.Kind == KindPush {
		v, ok, err := h.consume(ctx, tx, n, turn, cctx, call, action)
		if err != nil {
			return Verdict{}, false, err
		}
		if ok {
			return v, false, tx.Commit()
		}
	}
	if action.Kind == KindNetwork {
		var v Verdict
		err := tx.QueryRowContext(ctx, `SELECT id, kind, state, by, reason FROM outpost_guard_actions
			WHERE task_number = ? AND kind = 'network' AND host = ? AND state IN ('held', 'asked')
			ORDER BY created_at, rowid LIMIT 1`, n, action.Host).Scan(&v.ID, &v.Kind, &v.State, &v.By, &v.Reason)
		switch {
		case err == nil:
			return v, false, nil
		case !errors.Is(err, sql.ErrNoRows):
			return Verdict{}, false, err
		}
	}
	raw, err := json.Marshal(call)
	if err != nil {
		return Verdict{}, false, err
	}
	v = Verdict{ID: uuid.NewString(), Kind: action.Kind, State: StateHeld}
	if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_guard_actions
		(id, task_number, turn, kind, git_push, summary, host, call, state, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		v.ID, n, turn, action.Kind, action.GitPush, action.Summary, action.Host, string(raw), StateHeld,
		h.now().UTC().Format(timeLayout)); err != nil {
		return Verdict{}, false, err
	}
	return v, true, tx.Commit()
}

// consume lets the pre-push check of call through on an allowed git push
// of the turn that named each ref the check pushes but the session's
// branch, which it consumes; ok is false when no such push was allowed.
// The check is stored as allowed by whoever allowed that push, so the
// egress proxy lets through the push it checked.
func (h *Handlers) consume(ctx context.Context, tx *sql.Tx, n, turn int64, cctx Context, call Call, action Action) (v Verdict, ok bool, err error) {
	var in PrePushInput
	if json.Unmarshal(call.ToolInput, &in) != nil {
		return Verdict{}, false, nil
	}
	risky := riskyRefs(in, cctx.Branch)
	rows, err := tx.QueryContext(ctx, `SELECT id, by, call FROM outpost_guard_actions
		WHERE task_number = ? AND turn = ? AND kind = 'push' AND git_push = 1 AND consumed = 0 AND state = 'allowed'
		ORDER BY created_at, rowid`, n, turn)
	if err != nil {
		return Verdict{}, false, err
	}
	var allowed [][3]string
	for rows.Next() {
		var a [3]string
		if err := rows.Scan(&a[0], &a[1], &a[2]); err != nil {
			rows.Close()
			return Verdict{}, false, err
		}
		allowed = append(allowed, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Verdict{}, false, err
	}
	for _, a := range allowed {
		id, by := a[0], a[1]
		var push Call
		if json.Unmarshal([]byte(a[2]), &push) != nil || !names(Classify(push, cctx), in.Remote, risky) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_guard_actions SET consumed = 1 WHERE id = ?`, id); err != nil {
			return Verdict{}, false, err
		}
		raw, err := json.Marshal(call)
		if err != nil {
			return Verdict{}, false, err
		}
		now := h.now().UTC().Format(timeLayout)
		if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_guard_actions
			(id, task_number, turn, kind, summary, call, state, by, created_at, decided_at) VALUES (?, ?, ?, 'push', ?, ?, ?, ?, ?, ?)`,
			uuid.NewString(), n, turn, action.Summary, string(raw), StateAllowed, by, now, now); err != nil {
			return Verdict{}, false, err
		}
		return Verdict{ID: id, Kind: KindPush, State: StateAllowed, By: by}, true, nil
	}
	return Verdict{}, false, nil
}

// names reports whether the git push a named each ref, pushed to remote.
func names(a Action, remote string, refs []PrePushRef) bool {
	if a.AnyDest {
		return true
	}
	for _, r := range refs {
		if !slices.Contains(a.Dests, remote+" "+r.RemoteRef) {
			return false
		}
	}
	return true
}

// grant consumes an allowed push that covers each update of task n's
// push through the egress proxy to host: a pre-push check, or a push the
// proxy held, that pushed each update's new object to its ref on that
// host and let no push through yet. ok is false when there is none.
func (h *Handlers) grant(ctx context.Context, n int64, host string, updates []intercept.RefUpdate) (ok bool, err error) {
	rows, err := h.DB.QueryContext(ctx, `SELECT id, call FROM outpost_guard_actions
		WHERE task_number = ? AND kind = 'push' AND git_push = 0 AND consumed = 0 AND state = 'allowed'
		ORDER BY created_at, rowid`, n)
	if err != nil {
		return false, err
	}
	var allowed [][2]string
	for rows.Next() {
		var a [2]string
		if err := rows.Scan(&a[0], &a[1]); err != nil {
			rows.Close()
			return false, err
		}
		allowed = append(allowed, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, a := range allowed {
		var call Call
		var in PrePushInput
		if json.Unmarshal([]byte(a[1]), &call) != nil || (call.ToolName != PrePushTool && call.ToolName != ReceivePackTool) ||
			json.Unmarshal(call.ToolInput, &in) != nil || cloneHost(in.URL) != host || !pushed(in.Refs, updates) {
			continue
		}
		res, err := h.DB.ExecContext(ctx, `UPDATE outpost_guard_actions SET consumed = 1 WHERE id = ? AND consumed = 0`, a[0])
		if err != nil {
			return false, err
		}
		if k, err := res.RowsAffected(); err != nil {
			return false, err
		} else if k == 1 {
			return true, nil
		}
	}
	return false, nil
}

// pushed reports whether refs pushed each update's new object to its ref.
func pushed(refs []PrePushRef, updates []intercept.RefUpdate) bool {
	for _, u := range updates {
		if !slices.ContainsFunc(refs, func(r PrePushRef) bool { return r.RemoteRef == u.Ref && r.LocalSHA == u.New }) {
			return false
		}
	}
	return len(updates) > 0
}

// waitParam is a decimal number of seconds.
var waitParam = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

// poll serves GET /tasks/:n/guard/:id?wait=<seconds>: the action's state,
// once it is decided or after wait seconds of real time.
func (h *Handlers) poll(c echo.Context) error {
	n, err := sessionTask(c)
	if err != nil {
		return err
	}
	var wait time.Duration
	if c.QueryParams().Has("wait") {
		raw := c.QueryParam("wait")
		secs, err := strconv.ParseFloat(raw, 64)
		if !waitParam.MatchString(raw) || err != nil || secs > maxWait.Seconds() {
			return echo.NewHTTPError(http.StatusBadRequest, MsgBadWait)
		}
		wait = time.Duration(secs * float64(time.Second))
	}
	ctx := c.Request().Context()
	deadline := time.Now().Add(wait)
	for {
		v, err := read(ctx, h.DB, n, c.Param("id"))
		if errors.Is(err, sql.ErrNoRows) {
			return echo.NewHTTPError(http.StatusNotFound, MsgActionNotFound)
		}
		if err != nil {
			return err
		}
		left := time.Until(deadline)
		if v.State == StateAllowed || v.State == StateRefused || left <= 0 {
			return c.JSON(http.StatusOK, v)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(left, pollEvery)):
		}
	}
}

// read reads task n's action id.
func read(ctx context.Context, q Querier, n int64, id string) (Verdict, error) {
	var v Verdict
	err := q.QueryRowContext(ctx, `SELECT id, kind, state, by, reason FROM outpost_guard_actions WHERE id = ? AND task_number = ?`,
		id, n).Scan(&v.ID, &v.Kind, &v.State, &v.By, &v.Reason)
	return v, err
}

// context is what task n's calls are classified against: its branch, the
// repository, and the hosts it may reach: the defaults, the hub's, the
// session URL's, its workspace's and its own.
func (h *Handlers) context(ctx context.Context, n int64) (Context, error) {
	var branch, repo, hub, hubURL, hostsJSON string
	err := h.DB.QueryRowContext(ctx, `SELECT t.branch, w.repo, w.hub, w.hub_url, w.allowed_hosts
		FROM outpost_tasks t JOIN outpost_workspaces w ON w.id = t.workspace_id WHERE t.number = ?`, n).
		Scan(&branch, &repo, &hub, &hubURL, &hostsJSON)
	if err != nil {
		return Context{}, err
	}
	allowed := append([]string(nil), defaultHosts...)
	if hub != "gitlab" {
		allowed = append(allowed, cloneHost(repo))
	}
	if hub == "parley" || hub == "github" || hub == "gitlab" {
		// A GitLab repo is a project path, not a URL: the workspace
		// clones from its hub URL's host.
		allowed = append(allowed, hostOf(hubURL))
	}
	if h.SessionURL != nil {
		if u, err := url.Parse(h.SessionURL()); err == nil && u.Hostname() != "" {
			allowed = append(allowed, strings.ToLower(u.Hostname()))
		}
	}
	var hosts []string
	if err := json.Unmarshal([]byte(hostsJSON), &hosts); err != nil {
		return Context{}, fmt.Errorf("reading the allowed hosts of task %d's workspace: %w", n, err)
	}
	allowed = append(allowed, hosts...)
	rows, err := h.DB.QueryContext(ctx, `SELECT host FROM outpost_task_hosts WHERE task_number = ?`, n)
	if err != nil {
		return Context{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var host string
		if err := rows.Scan(&host); err != nil {
			return Context{}, err
		}
		allowed = append(allowed, host)
	}
	if err := rows.Err(); err != nil {
		return Context{}, err
	}
	return Context{Branch: branch, Repo: RepoDir, Allowed: allowed}, nil
}

// cloneHost is the host of a clone URL or scp-like address.
func cloneHost(repo string) string {
	if h, ok := copyHost(repo); ok {
		return h
	}
	return hostOf(repo)
}

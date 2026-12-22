// Package tasks creates members' agent tasks and runs each one's session:
// a container of its own from the workspace's image, with one volume
// holding the repository on the task's branch, the workspace's scripts
// and the agent, whose output is kept as the task's transcript. Only a
// task's owner reads or drives it.
package tasks

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/team"
	"github.com/agent-fox-dev/outpost/internal/vault"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// SweepEvery is how often a running server deletes the volumes of tasks
// archived long ago.
const SweepEvery = 24 * time.Hour

// The defaults of the task rules' timers.
const (
	SleepCheckEvery = time.Minute
	CheckinTick     = 30 * time.Second
	CIPollEvery     = 60 * time.Second
)

// The defaults of Options.
const (
	DefaultCPUs     = 2
	DefaultMemoryMB = 4096
	DefaultMaxAwake = 40
)

// Options are the server's settings for task sessions. A zero field takes
// its default.
type Options struct {
	// CPUs and MemoryMB limit each task's container.
	CPUs     float64
	MemoryMB int
	// MaxAwake is how many tasks may have a running container at once.
	MaxAwake int
	// SweepEvery is how often the volumes of tasks archived long ago are
	// deleted.
	SweepEvery time.Duration
	// Now is the clock every time of the task rules is read from: the end
	// of the last turn, the last client action, check-ins, CI waits and
	// tickets.
	Now func() time.Time
	// IdleScale multiplies the idle timeout, the 15 minutes without a
	// client and the 60 minutes of a CI wait; the notices keep their
	// minutes.
	IdleScale float64
	// SleepCheckEvery, CheckinTick and CIPollEvery are how often the idle
	// tasks are checked for sleep, the due check-ins delivered and the CI
	// waits polled.
	SleepCheckEvery time.Duration
	CheckinTick     time.Duration
	CIPollEvery     time.Duration
	// TaskNetwork is the network every task's container joins, on which
	// the server reaches its services.
	TaskNetwork string
	// PreviewWait and TerminalWait bound how long a preview request waits
	// for its port and a terminal for its task's container.
	PreviewWait  time.Duration
	TerminalWait time.Duration
	// ProxyCA is the egress proxy's CA certificate in PEM, which every
	// session trusts.
	ProxyCA []byte
	// CABundlePaths are where a task's image may keep its CA bundle, tried
	// in order.
	CABundlePaths []string
	// CodexLogins refreshes the Codex ChatGPT logins on the server; nil
	// gives a session the stored login as it is.
	CodexLogins *accounts.CodexLogins
}

// DefaultCABundlePaths are where images keep their CA bundle: Debian and
// Alpine, Fedora, and others.
var DefaultCABundlePaths = []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt", "/etc/ssl/cert.pem"}

// DefaultTaskNetwork is the network task containers join by default.
const DefaultTaskNetwork = "outpost"

// WithDefaults fills the zero fields with their defaults.
func (o Options) WithDefaults() Options {
	if o.CPUs <= 0 {
		o.CPUs = DefaultCPUs
	}
	if o.MemoryMB <= 0 {
		o.MemoryMB = DefaultMemoryMB
	}
	if o.MaxAwake <= 0 {
		o.MaxAwake = DefaultMaxAwake
	}
	if o.SweepEvery <= 0 {
		o.SweepEvery = SweepEvery
	}
	if o.TaskNetwork == "" {
		o.TaskNetwork = DefaultTaskNetwork
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.IdleScale <= 0 {
		o.IdleScale = 1
	}
	if o.SleepCheckEvery <= 0 {
		o.SleepCheckEvery = SleepCheckEvery
	}
	if o.CheckinTick <= 0 {
		o.CheckinTick = CheckinTick
	}
	if o.CIPollEvery <= 0 {
		o.CIPollEvery = CIPollEvery
	}
	if o.PreviewWait <= 0 {
		o.PreviewWait = PreviewWait
	}
	if o.TerminalWait <= 0 {
		o.TerminalWait = TerminalWait
	}
	if o.CABundlePaths == nil {
		o.CABundlePaths = DefaultCABundlePaths
	}
	return o
}

// The states of a task, and StateArchived.
const (
	StateQueued   = "queued"
	StateStarting = "starting"
	StateWorking  = "working"
	StateIdle     = "idle"
	StateFailed   = "failed"
	// StateHeld is a task a person took over: no session runs, nothing
	// wakes it, and its messages wait until it is resumed.
	StateHeld = "held"
	// StateOffered is a task created for another member: it is not
	// admitted, and takes no message, until they accept it.
	StateOffered = "offered"
)

// OfferFor offers task n, created by ownerID in tx, to the member named
// by to (an id or a username); internal/delegation sets it. Its error
// fails the create.
var OfferFor func(ctx context.Context, tx *sql.Tx, n int64, title, ownerID, to string) error

// The refusals of the task endpoints.
const (
	MsgTaskNotFound  = "task not found"
	MsgBadAgent      = accounts.MsgBadAgent
	MsgBadModel      = "model must be 1 to 128 characters"
	MsgBadPrompt     = "prompt must be 1 to 100000 bytes"
	MsgBadTitle      = "title must be 1 to 200 characters"
	MsgBadBaseBranch = "base_branch must be a branch name"
	MsgNotRunning    = "task is not idle or working"
	MsgAsleep        = "task is asleep; send it a message to wake it"
	MsgBadIdle       = "idle_timeout_m must be 5, 10, 15 or 30"
	MsgBadPermMode   = "mode must be auto or full"
	MsgCodexAuto     = "auto mode needs claude-code; codex runs in full mode"
	MsgSessionPatch  = "a session cannot change its task's settings"
	MsgOffered       = "task is offered"
	MsgBadFor        = "for must be a member's id or username"
	MsgBadOwner      = "owner must be a member's id or username"
)

// errOffered is the refusal of a message or resume of an offered task.
var errOffered = errors.New(MsgOffered)

// msgNoBranch is the refusal of a base branch the repository lacks.
func msgNoBranch(branch string) string { return "base branch " + branch + " not found" }

// The limits of a task's fields.
const (
	maxModelRunes = 128
	maxPromptSize = 100000
	maxTitleRunes = 200
)

// Handlers serves the task endpoints.
type Handlers struct {
	DB    *apikit.DB
	Vault *vault.Vault
	// OpenHub opens a workspace's hub; nil means hub.Open.
	OpenHub func(hub.Spec) (hub.Hub, error)
	// Runner runs the tasks' sessions.
	Runner *Runner
	TeamID string
}

// Register mounts the task endpoints under /tasks of the API group, behind
// the team's membership check. Reads need tasks:read of a personal access
// token, writes tasks:drive. Every route of a task admits a role on it, at
// least a watcher, a driver or its owner (taskAt); a member with none gets
// 404 MsgTaskNotFound.
func (h *Handlers) Register(api *echo.Group) {
	g := api.Group("/tasks", team.RequireMember(h.DB.SqlDB, h.TeamID), h.clientAction)
	g.POST("", h.drive(h.create))
	g.GET("", h.read(h.list))
	g.GET("/:n", h.read(h.get))
	g.PATCH("/:n", h.drive(h.patch))
	g.GET("/:n/transcript", h.read(h.transcript))
	g.POST("/:n/setup", h.drive(h.setup))
	g.POST("/:n/messages", h.drive(h.sendMessage))
	g.GET("/:n/messages", h.read(h.messages))
	g.DELETE("/:n/messages/:id", h.drive(h.withdraw))
	g.POST("/:n/retry", h.drive(h.retry))
	g.POST("/:n/archive", h.drive(h.archive))
	g.POST("/:n/checkins", h.drive(h.scheduleCheckin))
	g.GET("/:n/checkins", h.read(h.listCheckins))
	g.DELETE("/:n/checkins/:id", h.drive(h.cancelCheckin))
	g.POST("/:n/ci-waits", h.drive(h.startCIWait))
	g.GET("/:n/services", h.read(h.listServices))
	g.POST("/:n/previews", h.drive(h.openPreview))
	g.POST("/:n/terminal", h.drive(h.openTerminal))
	g.GET("/:n/access", h.read(h.getAccess))
	g.PUT("/:n/access", h.drive(noSession(h.putAccess)))
	g.PUT("/:n/grants/:user", h.drive(noSession(h.putGrant)))
	g.DELETE("/:n/grants/:user", h.drive(noSession(h.deleteGrant)))
	g.POST("/:n/stop", h.drive(noSession(h.stop)))
	g.POST("/:n/notes", h.drive(noSession(h.postNote)))
	g.POST("/:n/comments", h.drive(noSession(h.postComment)))
	g.GET("/:n/diff", h.read(h.getDiff))
	g.GET("/:n/thread", h.read(h.thread))
	g.POST("/:n/takeover", h.drive(noSession(h.takeover)))
	g.POST("/:n/resume", h.drive(noSession(h.resume)))
}

// read wraps a reading handler with the scope check tasks:read.
func (h *Handlers) read(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if err := apikit.RequirePermission(c, "tasks", "read"); err != nil {
			return err
		}
		return next(c)
	}
}

// drive wraps a writing handler with the scope check tasks:drive.
func (h *Handlers) drive(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if err := apikit.RequirePermission(c, "tasks", "drive"); err != nil {
			return err
		}
		return next(c)
	}
}

func (h *Handlers) openHub(spec hub.Spec) (hub.Hub, error) {
	if h.OpenHub != nil {
		return h.OpenHub(spec)
	}
	return hub.Open(spec)
}

// ScriptRun is one run of a workspace script.
type ScriptRun struct {
	Name     string `json:"name"`
	ExitCode int    `json:"exit_code"`
	// OutputTail is the last ScriptLines lines of its output.
	OutputTail string `json:"output_tail"`
}

// WorkspaceRef names a task's workspace.
type WorkspaceRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// View is a task as the API answers it.
type View struct {
	Number         int64        `json:"number"`
	Title          string       `json:"title"`
	Workspace      WorkspaceRef `json:"workspace"`
	BaseBranch     string       `json:"base_branch"`
	Branch         string       `json:"branch"`
	Agent          string       `json:"agent"`
	Model          string       `json:"model"`
	Owner          string       `json:"owner"`
	State          string       `json:"state"`
	Failure        *string      `json:"failure"`
	Scripts        []ScriptRun  `json:"scripts"`
	CreatedAt      string       `json:"created_at"`
	ArchivedAt     *string      `json:"archived_at"`
	FilesDeletedAt *string      `json:"files_deleted_at"`
	// IdleTimeoutM is how many minutes after its last turn the idle task
	// may sleep.
	IdleTimeoutM int `json:"idle_timeout_m"`
	// Mode is the task's permission mode, ModeAuto or ModeFull.
	Mode string `json:"mode"`
	// Status is the task's status for the caller, when a status hook is
	// registered (SetStatus).
	Status string `json:"status,omitempty"`
	// Role is the caller's role on the task, in the list of the tasks
	// shared with them (GET /tasks?shared=true).
	Role string `json:"role,omitempty"`
	// HeldBy is the id of the member who took the held task over; null
	// for a task that is not held.
	HeldBy *string `json:"held_by"`
	// Parent is the task that spawned this one, absent for a task created
	// by a person; BaseSHA is the commit it started from.
	Parent  *ParentRef `json:"parent,omitempty"`
	BaseSHA string     `json:"base_sha,omitempty"`
}

// ParentRef names the task that spawned a child.
type ParentRef struct {
	Kind   string `json:"kind"`
	Number int64  `json:"number"`
}

// task is a stored task.
type task struct {
	id             string
	number         int64
	title          string
	workspaceID    string
	workspaceName  string
	baseBranch     string
	branch         string
	agent          string
	model          string
	prompt         string
	sessionID      string
	agentSessionID string
	ownerID        string
	accountID      string
	state          string
	failure        sql.NullString
	scripts        string
	containerID    string
	forkURL        string
	setupDone      bool
	promptSent     bool
	archivedAt     sql.NullString
	filesDeletedAt sql.NullString
	createdAt      string
	idleTimeoutM   int
	wokenBy        string
	services       string
	mode           string
	heldBy         string
	resumeBy       string
	restartDue     bool
	baseSHA        string
	parentKind     string
	parent         int64
}

// taskColumns are the columns a task is read from, in the order scanTask
// takes them; the workspace's name comes from the join with
// outpost_workspaces w.
const taskColumns = `t.id, t.number, t.title, t.workspace_id, w.name, t.base_branch, t.branch, t.agent, t.model,
	t.prompt, t.session_id, t.agent_session_id, t.owner_id, t.account_id, t.state, t.failure, t.scripts,
	t.container_id, t.fork_url, t.setup_done, t.prompt_sent, t.archived_at, t.files_deleted_at, t.created_at,
	t.idle_timeout_m, t.woken_by, t.services, t.mode, t.held_by, t.resume_by, t.restart_due, t.base_sha,
	COALESCE(t.parent_kind, ''), COALESCE(t.parent, 0)`

const taskFrom = ` FROM outpost_tasks t JOIN outpost_workspaces w ON w.id = t.workspace_id`

type scanner interface{ Scan(dest ...any) error }

func scanTask(row scanner) (*task, error) {
	var t task
	err := row.Scan(&t.id, &t.number, &t.title, &t.workspaceID, &t.workspaceName, &t.baseBranch, &t.branch,
		&t.agent, &t.model, &t.prompt, &t.sessionID, &t.agentSessionID, &t.ownerID, &t.accountID, &t.state,
		&t.failure, &t.scripts, &t.containerID, &t.forkURL, &t.setupDone, &t.promptSent, &t.archivedAt,
		&t.filesDeletedAt, &t.createdAt, &t.idleTimeoutM, &t.wokenBy, &t.services, &t.mode, &t.heldBy, &t.resumeBy, &t.restartDue, &t.baseSHA,
		&t.parentKind, &t.parent)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// errNoTask is the error of a task number that names no task.
var errNoTask = errors.New(MsgTaskNotFound)

// loadTask reads task n.
func loadTask(ctx context.Context, db *sql.DB, n int64) (*task, error) {
	t, err := scanTask(db.QueryRowContext(ctx, `SELECT `+taskColumns+taskFrom+` WHERE t.number = ?`, n))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNoTask
	}
	return t, err
}

// viewFor is t's view for the caller, with the caller's status of it.
func (h *Handlers) viewFor(c echo.Context, t *task) View {
	v := t.view()
	if me, err := team.CallerID(c); err == nil {
		v.Status = statusOf(c.Request().Context(), h.DB.SqlDB, t.number, t.state, me)
	}
	return v
}

// view is the task as the API answers it.
func (t *task) view() View {
	v := View{
		Number: t.number, Title: t.title, Workspace: WorkspaceRef{ID: t.workspaceID, Name: t.workspaceName},
		BaseBranch: t.baseBranch, Branch: t.branch, Agent: t.agent, Model: t.model, Owner: t.ownerID,
		State: t.state, Scripts: []ScriptRun{}, CreatedAt: t.createdAt, IdleTimeoutM: t.idleTimeoutM, Mode: t.mode,
	}
	if t.state == StateHeld && t.heldBy != "" {
		v.HeldBy = &t.heldBy
	}
	if t.parentKind != "" {
		v.Parent, v.BaseSHA = &ParentRef{Kind: t.parentKind, Number: t.parent}, t.baseSHA
	}
	if t.failure.Valid {
		v.Failure = &t.failure.String
	}
	if t.archivedAt.Valid {
		v.ArchivedAt = &t.archivedAt.String
	}
	if t.filesDeletedAt.Valid {
		v.FilesDeletedAt = &t.filesDeletedAt.String
	}
	_ = json.Unmarshal([]byte(t.scripts), &v.Scripts)
	if v.Scripts == nil {
		v.Scripts = []ScriptRun{}
	}
	return v
}

// at reads the task :n names for a caller whose role on it is at least
// level (taskAt).
func (h *Handlers) at(c echo.Context, level MemberRole) (*task, error) {
	t, _, err := h.taskAt(c, level)
	return t, err
}

// text reads the string field key: present is false for an absent or null
// field, and ok is false only for a value that is not a string.
func text(fields map[string]json.RawMessage, key string) (v string, present, ok bool) {
	raw, found := fields[key]
	if !found || string(raw) == "null" {
		return "", false, true
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", true, false
	}
	return v, true, true
}

func bad(message string) error { return echo.NewHTTPError(http.StatusBadRequest, message) }

// request is a create body, once checked.
type request struct {
	agent, model, prompt, title, baseBranch, mode string
	forRef                                        string // the member it is created for
	// parentKind, parent and baseSHA are a spawned child's parent and
	// starting commit; also runs in the insert's transaction.
	parentKind string
	parent     int64
	baseSHA    string
	also       func(tx *sql.Tx, n int64) error
	ws         workspaces.Session
	account    accounts.Account
}

// readRequest checks the create body in the contract's order: the body,
// agent, mode, model, prompt, title, workspace, base branch, then the
// account.
// It writes nothing and starts nothing.
func (h *Handlers) readRequest(c echo.Context, ownerID string) (*request, error) {
	ctx := c.Request().Context()
	fields, err := team.ReadObject(c)
	if err != nil {
		return nil, err
	}
	r := &request{}
	var ok, present bool
	if r.agent, _, ok = text(fields, "agent"); !ok || !accounts.ValidAgent(r.agent) {
		return nil, bad(MsgBadAgent)
	}
	if r.mode, err = readMode(fields, r.agent); err != nil {
		return nil, err
	}
	if r.model, _, ok = text(fields, "model"); !ok || r.model == "" || utf8.RuneCountInString(r.model) > maxModelRunes {
		return nil, bad(MsgBadModel)
	}
	if r.prompt, _, ok = text(fields, "prompt"); !ok || r.prompt == "" || len(r.prompt) > maxPromptSize {
		return nil, bad(MsgBadPrompt)
	}
	r.title, present, ok = text(fields, "title")
	if !ok || (present && (r.title == "" || utf8.RuneCountInString(r.title) > maxTitleRunes)) {
		return nil, bad(MsgBadTitle)
	}
	if !present {
		r.title = defaultTitle(r.prompt)
	}
	ref, _, _ := text(fields, "workspace")
	if ref == "" {
		return nil, echo.NewHTTPError(http.StatusNotFound, workspaces.MsgNotFound)
	}
	if r.ws, err = workspaces.ForSession(ctx, h.DB.SqlDB, h.Vault, ref); err != nil {
		return nil, err
	}
	r.baseBranch, present, ok = text(fields, "base_branch")
	switch {
	case !ok || (present && strings.TrimSpace(r.baseBranch) == ""):
		return nil, bad(MsgBadBaseBranch)
	case !present:
		r.baseBranch = r.ws.DefaultBranch
	}
	if err := h.checkBranch(ctx, r.ws, r.baseBranch); err != nil {
		return nil, err
	}
	if r.forRef, present, ok = text(fields, "for"); !ok || (present && r.forRef == "") {
		return nil, bad(MsgBadFor)
	}
	if present {
		// The receiver's account is resolved when the task starts.
		return r, nil
	}
	r.account, err = accounts.Resolve(ctx, h.DB.SqlDB, ownerID, r.agent)
	if errors.Is(err, accounts.ErrNoAccount) {
		return nil, echo.NewHTTPError(http.StatusConflict, err.Error())
	}
	return r, err
}

// checkBranch asks the workspace's hub for the base branch: one it lacks
// answers 400, a hub that does not answer 503 with its error, and any
// other failure of the hub 502.
func (h *Handlers) checkBranch(ctx context.Context, ws workspaces.Session, branch string) error {
	hb, err := h.openHub(ws.Spec)
	if err != nil {
		return fmt.Errorf("opening the hub of workspace %s: %w", ws.Name, err)
	}
	ok, err := hb.HasBranch(ctx, branch)
	switch {
	case errors.Is(err, hub.ErrUnreachable):
		return echo.NewHTTPError(http.StatusServiceUnavailable, err.Error())
	case err != nil:
		return echo.NewHTTPError(http.StatusBadGateway, err.Error())
	case !ok:
		return bad(msgNoBranch(branch))
	}
	return nil
}

// defaultTitle is the prompt's first line that is not blank, trimmed and
// cut to maxTitleRunes characters.
func defaultTitle(prompt string) string {
	for line := range strings.Lines(prompt) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if utf8.RuneCountInString(line) > maxTitleRunes {
			line = string([]rune(line)[:maxTitleRunes])
		}
		return line
	}
	return ""
}

// create serves POST /tasks: it checks the body, stores the task queued
// with the next number and has the runner admit it, which starts its
// session when the awake limit allows.
func (h *Handlers) create(c echo.Context) error {
	ctx := c.Request().Context()
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	r, err := h.readRequest(c, me)
	if err != nil {
		return err
	}
	n, err := insertTask(ctx, h.DB.SqlDB, h.Runner.stamp(), me, r)
	if err != nil {
		return err
	}
	if r.forRef != "" {
		t, err := loadTask(ctx, h.DB.SqlDB, n)
		if err != nil {
			return err
		}
		return c.JSON(http.StatusCreated, h.viewFor(c, t))
	}
	state, err := h.Runner.Admit(ctx, n)
	if err != nil {
		return err
	}
	t, err := loadTask(ctx, h.DB.SqlDB, n)
	if err != nil {
		return err
	}
	// The answer holds the state the admission gave the task, which its
	// start may already have moved on.
	t.state = state
	return c.JSON(http.StatusCreated, h.viewFor(c, t))
}

// insert stores the task queued, with the number after the last task's,
// taken in the insert's transaction, and returns the number. A task for
// another member is stored offered, and offered to them in that
// transaction.
func insertTask(ctx context.Context, db *sql.DB, stamp, ownerID string, r *request) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var n int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(number), 0) + 1 FROM outpost_tasks`).Scan(&n); err != nil {
		return 0, err
	}
	title := r.title
	if title == "" {
		title = fmt.Sprintf("Task %d", n)
	}
	secret := make([]byte, 24)
	if _, err := rand.Read(secret); err != nil {
		return 0, err
	}
	state := StateQueued
	if r.forRef != "" {
		state = StateOffered
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO outpost_tasks (id, number, title, workspace_id, base_branch, branch, agent, model, prompt,
		   owner_id, account_id, state, created_at, last_client_at, mode, proxy_secret, parent_kind, parent, base_sha)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		uuid.NewString(), n, title, r.ws.ID, r.baseBranch, Branch(n), r.agent, r.model, r.prompt,
		ownerID, r.account.ID, state, time.Now().UTC().Format(audit.TimeLayout), stamp,
		r.mode, hex.EncodeToString(secret), nullable(r.parentKind), nullableInt(r.parent), r.baseSHA); err != nil {
		return 0, fmt.Errorf("storing the task: %w", err)
	}
	if r.also != nil {
		if err := r.also(tx, n); err != nil {
			return 0, err
		}
	}
	if r.forRef != "" {
		if OfferFor == nil {
			return 0, errors.New("no offers: internal/delegation is not linked")
		}
		if err := OfferFor(ctx, tx, n, title, ownerID, r.forRef); err != nil {
			return 0, err
		}
	}
	if _, err := events.Publish(ctx, tx, events.Task(events.TaskCreated, n, ownerID, map[string]any{
		"number": n, "title": title, "workspace": map[string]string{"id": r.ws.ID, "name": r.ws.Name},
	})); err != nil {
		return 0, err
	}
	return n, events.Commit(tx)
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullableInt(n int64) any {
	if n == 0 {
		return nil
	}
	return n
}

// CreateSpec is a task Create makes: a spawned child of Parent (of
// ParentKind) starting at BaseSHA, owned by Owner, in Workspace (an id or
// a name). Also runs in the insert's transaction with the task's number;
// its error is Create's and stores nothing.
type CreateSpec struct {
	Owner, Workspace, Agent, Model, Prompt, BaseBranch, Mode string
	ParentKind                                               string
	Parent                                                   int64
	BaseSHA                                                  string
	Also                                                     func(tx *sql.Tx, n int64) error
}

// Create makes and admits the task of the spec through the runner ctx
// carries, as POST /tasks does, and answers its number; an admission that
// fails is logged, the task left queued. The owner's
// account is resolved now; none leaves the first turn to ask for one.
func Create(ctx context.Context, spec CreateSpec) (int64, error) {
	r := runnerOf(ctx)
	if r == nil {
		return 0, errNoRunner
	}
	ws, err := workspaces.ForSession(ctx, r.db, r.vault, spec.Workspace)
	if err != nil {
		return 0, err
	}
	req := &request{agent: spec.Agent, model: spec.Model, prompt: spec.Prompt, title: defaultTitle(spec.Prompt),
		baseBranch: spec.BaseBranch, mode: spec.Mode, ws: ws, parentKind: spec.ParentKind, parent: spec.Parent,
		baseSHA: spec.BaseSHA, also: spec.Also}
	if req.account, err = accounts.Resolve(ctx, r.db, spec.Owner, spec.Agent); err != nil && !errors.Is(err, accounts.ErrNoAccount) {
		return 0, err
	}
	n, err := insertTask(ctx, r.db, r.stamp(), spec.Owner, req)
	if err != nil {
		return 0, err
	}
	// The task exists from here: one not admitted now waits queued for the
	// next admission.
	if _, err := r.Admit(ctx, n); err != nil {
		r.log.Warn("admitting a created task", "task", n, "error", err)
	}
	return n, nil
}

// The permission modes: in auto the guard holds a task's risky actions,
// in full every action runs.
const (
	ModeAuto = "auto"
	ModeFull = "full"
)

// readMode reads the mode of the fields for the agent: absent, auto for
// claude-code and full for codex; auto is refused for codex.
func readMode(fields map[string]json.RawMessage, agentName string) (string, error) {
	mode := ModeAuto
	if agentName == accounts.AgentCodex {
		mode = ModeFull
	}
	raw, present := fields["mode"]
	if !present {
		return mode, nil
	}
	if json.Unmarshal(raw, &mode) != nil || (mode != ModeAuto && mode != ModeFull) {
		return "", bad(MsgBadPermMode)
	}
	if mode == ModeAuto && agentName == accounts.AgentCodex {
		return "", bad(MsgCodexAuto)
	}
	return mode, nil
}

// Branch is the branch task n works on.
func Branch(n int64) string { return fmt.Sprintf("outpost/%d", n) }

// list serves GET /tasks: the caller's own tasks, newest first.
func (h *Handlers) list(c echo.Context) error {
	ctx := c.Request().Context()
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	if c.QueryParam("shared") == "true" {
		all, roles, err := sharedTasks(ctx, h.DB.SqlDB, me)
		if err != nil {
			return err
		}
		out := []View{}
		for i, t := range all {
			v := h.viewFor(c, t)
			v.Role = roles[i].String()
			out = append(out, v)
		}
		return c.JSON(http.StatusOK, map[string][]View{"tasks": out})
	}
	rows, err := h.DB.SqlDB.QueryContext(ctx,
		`SELECT `+taskColumns+taskFrom+` WHERE t.owner_id = ? ORDER BY t.number DESC`, me)
	if err != nil {
		return err
	}
	defer rows.Close()
	var all []*task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return err
		}
		all = append(all, t)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// The views are built once the rows are read: a status reads the
	// database too.
	rows.Close()
	out := []View{}
	for _, t := range all {
		out = append(out, h.viewFor(c, t))
	}
	return c.JSON(http.StatusOK, map[string][]View{"tasks": out})
}

// get serves GET /tasks/:n.
func (h *Handlers) get(c echo.Context) error {
	t, err := h.at(c, RoleWatcher)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, h.viewFor(c, t))
}

// setup serves POST /tasks/:n/setup: .agents/setup runs again in the
// task's running container, beside whatever runs there.
func (h *Handlers) setup(c echo.Context) error {
	t, err := h.at(c, RoleDriver)
	if err != nil {
		return err
	}
	if t.state == StateAsleep {
		return echo.NewHTTPError(http.StatusConflict, MsgAsleep)
	}
	if t.state != StateIdle && t.state != StateWorking {
		return echo.NewHTTPError(http.StatusConflict, MsgNotRunning)
	}
	if err := h.Runner.RerunSetup(t.number); err != nil {
		return err
	}
	return c.NoContent(http.StatusAccepted)
}

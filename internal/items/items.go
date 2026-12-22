// Package items holds the work items: units of autonomous work that a
// member hands Outpost, which plans each in sessions of its own on the
// item's branch and carries it from new to ready. Every member reads every
// item; its owner and the Admins act on it.
package items

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/notes"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// The kinds of item.
const (
	KindFeature = "feature"
	KindDefect  = "defect"
	KindChange  = "change"
)

// The limits of an item's title and text, in Unicode code points.
const (
	MaxTitle = 200
	MaxText  = 100000
)

// The messages of the item routes.
const (
	MsgNotFound          = "item not found"
	MsgWorkspaceNotFound = "workspace not found"
	MsgNoWorkspace       = "workspace is required"
	MsgBadKind           = "kind must be feature, defect or change"
	MsgBadTitle          = "title must be 1 to 200 characters"
	MsgBadText           = "text must be 1 to 100000 characters"
	MsgNoSpecRoot        = "initialise spec first"
	MsgNotJSONObject     = "body must be a JSON object"
	MsgOwnerOrAdmin      = "only the item's owner or an Admin can do this"
	MsgOnlyAdminReassign = "only an Admin can reassign an item"
	MsgSessionRunning    = "a session is running"
	MsgFullModeOnly      = "items run in full mode"
	MsgBadOwner          = "owner must be a member"
	MsgOffered           = "item is offered"
	// ActionReassign is the audited action of an Admin's reassign.
	ActionReassign = "item.reassign"
	// ActionTakeover and ActionGiveBack are the audit actions of an item
	// taken over and given back.
	ActionTakeover = "item.takeover"
	ActionGiveBack = "item.give_back"
	MsgBadFor      = "for must be a member's id or username"
)

// msgBadFlag refuses a flag that is not a boolean.
func msgBadFlag(key string) string { return key + " must be true or false" }

// msgUnknownState refuses a state filter that names no state.
func msgUnknownState(state string) string { return "unknown state " + state }

// msgLacksScope refuses a personal access token without the scope.
func msgLacksScope(scope string) string { return "this token lacks scope " + scope }

// Package is the spec package an item's plan is.
type Package struct {
	SpecID   string `json:"spec_id"`
	SpecName string `json:"spec_name"`
	SpecDir  string `json:"spec_dir"`
	Title    string `json:"title,omitempty"`
	Status   string `json:"status"`
	Head     string `json:"head,omitempty"`
}

// IssueRef is the hub issue an item was imported from.
type IssueRef struct {
	Number int64  `json:"number"`
	URL    string `json:"url"`
}

// Change is the item's draft change on its hub: a Parley change or a
// GitHub pull request.
type Change struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	NodeID string `json:"node_id,omitempty"`
	Draft  bool   `json:"draft"`
}

// Item is a stored work item.
type Item struct {
	Number        int64
	WorkspaceID   string
	Kind          string
	Title         string
	Text          string
	State         string
	Hold          string
	OwnerID       string
	Package       *Package
	PackageNumber string
	Branch        string
	ForkURL       string
	PlanApproval  bool
	Issue         *IssueRef
	SourceTask    int64 // 0 for none
	Parent        int64 // 0 for none
	Mode          string
	FailedStep    Step
	StepDue       Step
	WaitsNoticed  bool
	ReviewRound   int
	FindingsCount int
	Change        *Change
	// BaseSHA is the commit the item's work is counted from; "" before
	// its first implementer.
	BaseSHA string
	// DepsCheckedAt is the default branch's head the item's dependencies
	// were last checked at, and DepsWaiting the first that was not
	// finished then; "" for none.
	DepsCheckedAt string
	DepsWaiting   string
	CreatedAt     string
	UpdatedAt     string
	// LandingAt is when the item last moved into landing, "" before;
	// LandedSHA the commit its landing made, "" before. RepairOf is the
	// item a repair item repairs, 0 for any other; RevertedAt when its
	// landing was reverted, "" for none. LandFailures and Conflicts count
	// the failed and the conflicting land attempts in a row.
	LandingAt    string
	LandedSHA    string
	RepairOf     int64
	RevertedAt   string
	LandFailures int
	Conflicts    int
	// Running is true while a session of the item runs.
	Running bool
}

// Querier reads items: a database or a transaction.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// itemColumns are an item's columns, read by scanItem, the last whether a
// session of it runs.
const itemColumns = `number, workspace_id, kind, title, text, state, hold, owner_id, package, package_number, branch,
	fork_url, plan_approval, issue, COALESCE(source_task, 0), CASE WHEN parent_kind = 'item' THEN COALESCE(parent, 0) ELSE 0 END,
	mode, failed_step, step_due,
	waits_noticed, review_round, findings_count, change, base_sha, deps_checked_at_sha, deps_waiting, created_at, updated_at,
	COALESCE(landing_at, ''), landed_sha, COALESCE(repair_of, 0), COALESCE(reverted_at, ''), land_failures, conflicts,
	EXISTS(SELECT 1 FROM outpost_item_sessions s WHERE s.item_number = outpost_items.number AND s.state = 'running')`

type scanner interface{ Scan(dest ...any) error }

func scanItem(row scanner) (Item, error) {
	var it Item
	var pkg, issue, change sql.NullString
	var failed, due string
	if err := row.Scan(&it.Number, &it.WorkspaceID, &it.Kind, &it.Title, &it.Text, &it.State, &it.Hold, &it.OwnerID, &pkg,
		&it.PackageNumber, &it.Branch, &it.ForkURL, &it.PlanApproval, &issue, &it.SourceTask, &it.Parent, &it.Mode,
		&failed, &due, &it.WaitsNoticed, &it.ReviewRound, &it.FindingsCount, &change, &it.BaseSHA, &it.DepsCheckedAt, &it.DepsWaiting,
		&it.CreatedAt, &it.UpdatedAt,
		&it.LandingAt, &it.LandedSHA, &it.RepairOf, &it.RevertedAt, &it.LandFailures, &it.Conflicts,
		&it.Running); err != nil {
		return Item{}, err
	}
	it.FailedStep, it.StepDue = Step(failed), Step(due)
	for _, c := range []struct {
		raw sql.NullString
		dst any
	}{{pkg, &it.Package}, {issue, &it.Issue}, {change, &it.Change}} {
		if c.raw.Valid && c.raw.String != "" && c.raw.String != "null" {
			if err := json.Unmarshal([]byte(c.raw.String), c.dst); err != nil {
				return Item{}, fmt.Errorf("reading item %d: %w", it.Number, err)
			}
		}
	}
	return it, nil
}

// Load reads item n; ErrNotFound when there is none.
func Load(ctx context.Context, q Querier, n int64) (Item, error) {
	it, err := scanItem(q.QueryRowContext(ctx, `SELECT `+itemColumns+` FROM outpost_items WHERE number = ?`, n))
	if errors.Is(err, sql.ErrNoRows) {
		return Item{}, ErrNotFound
	}
	return it, err
}

// format is a time as the store keeps it.
func format(t time.Time) string { return t.UTC().Format(audit.TimeLayout) }

// marshal is data's JSON; data that cannot be marshalled is nil, which
// events.Publish refuses.
func marshal(data any) json.RawMessage {
	raw, err := json.Marshal(data)
	if err != nil {
		return nil
	}
	return raw
}

// jsonColumn is v's JSON for a column that holds JSON, NULL for a nil v.
func jsonColumn(v any) any {
	raw, err := json.Marshal(v)
	if err != nil || string(raw) == "null" {
		return nil
	}
	return string(raw)
}

// Branch is item n's branch.
func Branch(n int64) string { return "item-" + strconv.FormatInt(n, 10) }

// Ref is item n's ref in decisions and notes: its number in decimal.
func Ref(n int64) string { return strconv.FormatInt(n, 10) }

// Person is a member as the item view names one.
type Person struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

// WorkspaceRef is a workspace as the item view names one.
type WorkspaceRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// View is an item as the API answers it.
type View struct {
	Number       int64        `json:"number"`
	Workspace    WorkspaceRef `json:"workspace"`
	Kind         string       `json:"kind"`
	Title        string       `json:"title"`
	Text         string       `json:"text"`
	State        string       `json:"state"`
	Hold         *string      `json:"hold"`
	Owner        Person       `json:"owner"`
	Package      *Package     `json:"package"`
	Branch       string       `json:"branch"`
	PlanApproval bool         `json:"plan_approval"`
	Mode         string       `json:"mode"`
	Issue        *IssueRef    `json:"issue,omitempty"`
	SourceTask   *int64       `json:"source_task,omitempty"`
	Parent       *int64       `json:"parent,omitempty"`
	Change       *Change      `json:"change,omitempty"`
	CreatedAt    string       `json:"created_at"`
	UpdatedAt    string       `json:"updated_at"`
}

// view is the item as the API answers it, its workspace's name and its
// owner's username read with q.
func view(ctx context.Context, q Querier, it Item) View {
	v := View{
		Number: it.Number, Workspace: WorkspaceRef{ID: it.WorkspaceID}, Kind: it.Kind, Title: it.Title, Text: it.Text,
		State: it.State, Owner: Person{ID: it.OwnerID}, Package: it.Package, Branch: it.Branch,
		PlanApproval: it.PlanApproval, Mode: it.Mode, Issue: it.Issue, Change: it.Change,
		CreatedAt: it.CreatedAt, UpdatedAt: it.UpdatedAt,
	}
	if it.Hold != "" {
		hold := it.Hold
		v.Hold = &hold
	}
	if it.SourceTask != 0 {
		v.SourceTask = &it.SourceTask
	}
	if it.Parent != 0 {
		v.Parent = &it.Parent
	}
	_ = q.QueryRowContext(ctx, `SELECT name FROM outpost_workspaces WHERE id = ?`, it.WorkspaceID).Scan(&v.Workspace.Name)
	v.Owner.Username = usernameOf(ctx, q, it.OwnerID)
	return v
}

// usernameOf is the user's username, "" for none.
func usernameOf(ctx context.Context, q Querier, userID string) string {
	var name string
	_ = q.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, userID).Scan(&name)
	return name
}

// Register mounts the item routes under /items of the API group, behind
// the team's membership check. Reads need items:read of a personal access
// token, writes items:write.
func (h *Handlers) Register(api *echo.Group) {
	g := api.Group("/items", team.RequireMember(h.DB.SqlDB, h.TeamID))
	g.POST("", h.write(h.create))
	g.GET("", h.read(h.list))
	g.GET("/:n", h.read(h.get))
	g.PATCH("/:n", h.write(h.patch))
	g.POST("/:n/pause", h.write(h.act(EventPause, "paused")))
	g.POST("/:n/resume", h.write(h.act(EventResume, "resumed")))
	g.POST("/:n/abandon", h.write(h.act(EventAbandon, "abandoned")))
	g.POST("/:n/give-back", h.write(h.act(EventGiveBack, "given back")))
	g.POST("/:n/takeover", h.write(h.takeover))
	g.POST("/:n/plan", h.write(h.plan))
	g.POST("/:n/implement", h.write(h.implement))
	g.POST("/:n/notes", h.write(h.postNote))
	g.GET("/:n/thread", h.read(h.thread))
	g.GET("/:n/versions", h.read(h.listVersions))
	g.GET("/:n/lands", h.read(h.listLands))
	g.POST("/:n/land", h.write(h.landNow))
	h.registerPromote(api)
	h.registerDone(api)
}

// scope wraps a handler with the check of the scope items:<action>.
func scope(action string, next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if err := apikit.RequirePermission(c, "items", action); err != nil {
			return echo.NewHTTPError(http.StatusForbidden, msgLacksScope("items:"+action))
		}
		return next(c)
	}
}

func (h *Handlers) read(next echo.HandlerFunc) echo.HandlerFunc  { return scope("read", next) }
func (h *Handlers) write(next echo.HandlerFunc) echo.HandlerFunc { return scope("write", next) }

func bad(message string) error { return echo.NewHTTPError(http.StatusBadRequest, message) }

func conflict(message string) error { return echo.NewHTTPError(http.StatusConflict, message) }

// answer maps an error of the item store to its answer: a *StateError
// 409, ErrNotFound 404.
func answer(err error) error {
	var se *StateError
	switch {
	case errors.As(err, &se):
		return conflict(se.Error())
	case errors.Is(err, ErrNotFound):
		return echo.NewHTTPError(http.StatusNotFound, MsgNotFound)
	}
	return err
}

// caller is the person calling, or the admin token: their user id ("" for
// the admin token), username and whether they are an Admin.
type caller struct {
	ID, Username string
	Admin        bool
}

// callerOf reads who calls.
func (h *Handlers) callerOf(c echo.Context) (caller, error) {
	info := apikit.GetAuthInfo(c)
	if info == nil {
		return caller{}, echo.NewHTTPError(http.StatusUnauthorized, "unauthorized")
	}
	if info.CredentialType == "admin_token" {
		return caller{Username: "the admin token", Admin: true}, nil
	}
	ctx := c.Request().Context()
	me := caller{ID: info.UserID, Username: usernameOf(ctx, h.DB.SqlDB, info.UserID)}
	if err := h.DB.SqlDB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM org_members m JOIN users u ON u.id = m.user_id
		WHERE m.org_id = ? AND m.user_id = ? AND u.role = 'admin')`, h.TeamID, info.UserID).Scan(&me.Admin); err != nil {
		return caller{}, err
	}
	return me, nil
}

// number reads the route's item number; one that is not a number names no
// item.
func number(c echo.Context) (int64, error) {
	n, err := strconv.ParseInt(c.Param("n"), 10, 64)
	if err != nil || n <= 0 {
		return 0, echo.NewHTTPError(http.StatusNotFound, MsgNotFound)
	}
	return n, nil
}

// fields reads the body as a JSON object.
func fields(c echo.Context) (map[string]json.RawMessage, error) {
	var f map[string]json.RawMessage
	if err := json.NewDecoder(c.Request().Body).Decode(&f); err != nil || f == nil {
		return nil, bad(MsgNotJSONObject)
	}
	return f, nil
}

// text reads a string field: its value, whether it is present (and not
// null) and whether it is a string.
func text(f map[string]json.RawMessage, key string) (v string, present, ok bool) {
	raw, found := f[key]
	if !found || string(raw) == "null" {
		return "", false, true
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", true, false
	}
	return v, true, true
}

// flag reads a boolean field, def when it is absent.
func flag(f map[string]json.RawMessage, key string, def bool) (bool, error) {
	raw, found := f[key]
	if !found || string(raw) == "null" {
		return def, nil
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return false, bad(msgBadFlag(key))
	}
	return v, nil
}

// newItem is an item to create.
type newItem struct {
	workspace    string
	kind         string
	title        string
	text         string
	plan         bool
	planApproval bool
	issue        *IssueRef
	sourceTask   int64
	parent       int64
	pkg          *Package
	state        string
	// issueNumber and packageRef are the issue or the package the item is
	// made of; 0 and "" for an item of text.
	issueNumber int64
	packageRef  string
	// forRef is the member the item is created for, "" for none.
	forRef string
}

// OfferFor offers item n, created by ownerID in tx, to the member named
// by to (an id or a username) and answers the offer's id;
// internal/delegation sets it. Its error fails the create.
var OfferFor func(ctx context.Context, tx *sql.Tx, n int64, title, ownerID, to string) (string, error)

// OfferDecided ends in tx the offer that item n was created with, when it
// has one: accepted, the item plans when its create asked it to; else it
// stays new with its creator.
func OfferDecided(ctx context.Context, tx *sql.Tx, n int64, accepted bool) error {
	var offer string
	var plan bool
	if err := tx.QueryRowContext(ctx, `SELECT offer_id, offer_plan FROM outpost_items WHERE number = ?`, n).Scan(&offer, &plan); err != nil {
		return err
	}
	if offer == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET offer_id = '', offer_plan = 0 WHERE number = ?`, n); err != nil {
		return err
	}
	if accepted && plan {
		return startPlanning(ctx, tx, n)
	}
	return nil
}

// recordOn records the actor's action on item n, with no details, in tx.
func recordOn(ctx context.Context, tx *sql.Tx, n int64, actor audit.Actor, action string) error {
	return audit.Record(ctx, tx, audit.Entry{
		At: clock.From(ctx)(), Actor: actor, Action: action, SubjectKind: "item", SubjectID: Ref(n),
		Details: map[string]any{},
	})
}

// OnReassign, when set, runs in the transaction of an Admin's reassign of
// item n: internal/delegation withdraws the item's open offer.
var OnReassign func(ctx context.Context, tx *sql.Tx, n int64, actor audit.Actor) error

// CreateSpec is an item Create makes: a change of Title and Text in
// Workspace (its id), owned by Owner, planning at once, a child of the
// task Parent starting at BaseSHA.
type CreateSpec struct {
	Workspace, Title, Text, Owner string
	Parent                        int64
	BaseSHA                       string
}

// Create stores the item of the spec in tx, planning, with the notice
// "spawned by task <parent>", and answers its number; WakeFrom has the
// loop take it up once tx commits.
func Create(ctx context.Context, tx *sql.Tx, spec CreateSpec) (int64, error) {
	ni := newItem{state: StateNew, workspace: spec.Workspace, kind: KindChange, title: spec.Title, text: spec.Text,
		plan: true, planApproval: true}
	n, err := insert(ctx, tx, ni, spec.Owner, fmt.Sprintf("spawned by task %d", spec.Parent))
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE outpost_items SET parent_kind = 'task', parent = ?, base_sha = ? WHERE number = ?`,
		spec.Parent, spec.BaseSHA, n)
	return n, err
}

// WakeFrom has the loop of the item handlers ctx carries look for due
// steps now; without them it does nothing.
func WakeFrom(ctx context.Context) {
	if h := handlersOf(ctx); h != nil {
		h.Wake()
	}
}

// offered reports whether item n waits for the member it was created
// for.
func offered(ctx context.Context, q Querier, n int64) (bool, error) {
	var offer string
	err := q.QueryRowContext(ctx, `SELECT offer_id FROM outpost_items WHERE number = ?`, n).Scan(&offer)
	return offer != "", err
}

// validKind reports whether kind is an item's kind.
func validKind(kind string) bool {
	return kind == KindFeature || kind == KindDefect || kind == KindChange
}

// validTitle and validText check an item's title and text in code points.
func validTitle(s string) bool { n := utf8.RuneCountInString(s); return n >= 1 && n <= MaxTitle }
func validText(s string) bool  { n := utf8.RuneCountInString(s); return n >= 1 && n <= MaxText }

// workspaceFor resolves the workspace ref names, by id, else by name, and
// answers its id when it accepts items and has a spec root: 404, or 409
// with its items reason or MsgNoSpecRoot.
func workspaceFor(ctx context.Context, q Querier, ref string) (string, error) {
	var id, reason string
	var allowed, root bool
	err := q.QueryRowContext(ctx, `SELECT id, items_allowed, items_reason, spec_root FROM outpost_workspaces
		WHERE id = ?1 OR name = ?1 ORDER BY id = ?1 DESC LIMIT 1`, ref).Scan(&id, &allowed, &reason, &root)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", echo.NewHTTPError(http.StatusNotFound, MsgWorkspaceNotFound)
	case err != nil:
		return "", err
	case !allowed:
		return "", conflict(reason)
	case !root:
		return "", conflict(MsgNoSpecRoot)
	}
	return id, nil
}

// create serves POST /items {workspace, kind, title, text, plan,
// plan_approval}: the item, numbered across the install, owned by the
// caller, new, and planning at once when plan is true (the default). The
// body is checked before the workspace; nothing is stored on a refusal.
func (h *Handlers) create(c echo.Context) error {
	me, err := h.callerOf(c)
	if err != nil {
		return err
	}
	if me.ID == "" {
		return echo.NewHTTPError(http.StatusForbidden, team.MsgAdminTokenNotPerson)
	}
	f, err := fields(c)
	if err != nil {
		return err
	}
	ni, err := h.readNewItem(f)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	if ni.workspace, err = workspaceFor(ctx, h.DB.SqlDB, ni.workspace); err != nil {
		return err
	}
	if err := h.resolveSource(ctx, &ni); err != nil {
		return err
	}
	var n int64
	// An item for another member plans, when asked, once they accept it.
	plan := ni.plan
	if ni.forRef != "" {
		ni.plan = false
	}
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		var err error
		if n, err = insert(ctx, tx, ni, me.ID, "created by "+me.Username); err != nil || ni.forRef == "" {
			return err
		}
		if OfferFor == nil {
			return errors.New("no offers: internal/delegation is not linked")
		}
		offer, err := OfferFor(ctx, tx, n, ni.title, me.ID, ni.forRef)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE outpost_items SET offer_id = ?, offer_plan = ? WHERE number = ?`, offer, plan, n)
		return err
	})
	if err != nil {
		return err
	}
	h.Wake()
	return h.answerItem(c, http.StatusCreated, n)
}

// readNewItem reads and checks the body's fields of a new item:
// workspace, kind, the source, then the flags.
func (h *Handlers) readNewItem(f map[string]json.RawMessage) (newItem, error) {
	ni := newItem{state: StateNew}
	workspace, _, ok := text(f, "workspace")
	if !ok || workspace == "" {
		return ni, bad(MsgNoWorkspace)
	}
	ni.workspace = workspace
	kind, _, ok := text(f, "kind")
	if !ok || !validKind(kind) {
		return ni, bad(MsgBadKind)
	}
	ni.kind = kind
	if err := readSource(f, &ni); err != nil {
		return ni, err
	}
	var err error
	if ni.plan, err = flag(f, "plan", true); err != nil {
		return ni, err
	}
	if ni.planApproval, err = flag(f, "plan_approval", true); err != nil {
		return ni, err
	}
	var present bool
	if ni.forRef, present, ok = text(f, "for"); !ok || (present && ni.forRef == "") {
		return ni, bad(MsgBadFor)
	}
	return ni, nil
}

// readText reads the title and the text of an item typed in.
func readText(f map[string]json.RawMessage, ni *newItem) error {
	title, _, ok := text(f, "title")
	if !ok || !validTitle(title) {
		return bad(MsgBadTitle)
	}
	body, _, ok := text(f, "text")
	if !ok || !validText(body) {
		return bad(MsgBadText)
	}
	ni.title, ni.text = title, body
	return nil
}

// insert stores the new item in tx, owned by owner, with its first
// notice, publishes item.created, starts its planning when asked, and
// answers its number.
func insert(ctx context.Context, tx *sql.Tx, ni newItem, owner, notice string) (int64, error) {
	var n int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(number), 0) + 1 FROM outpost_items`).Scan(&n); err != nil {
		return 0, err
	}
	now := format(clock.From(ctx)())
	var sourceTask, parent any
	if ni.sourceTask != 0 {
		sourceTask = ni.sourceTask
	}
	if ni.parent != 0 {
		parent = ni.parent
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_items (number, workspace_id, kind, title, text, state, owner_id,
		package, branch, plan_approval, issue, source_task, parent, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		n, ni.workspace, ni.kind, ni.title, ni.text, ni.state, owner, jsonColumn(ni.pkg), Branch(n), ni.planApproval,
		jsonColumn(ni.issue), sourceTask, parent, now, now); err != nil {
		return 0, err
	}
	if err := addNotice(ctx, tx, n, notice); err != nil {
		return 0, err
	}
	it, err := Load(ctx, tx, n)
	if err != nil {
		return 0, err
	}
	if _, err := events.Publish(ctx, tx, events.Event{Type: EventTypeCreated, Data: marshal(view(ctx, tx, it))}); err != nil {
		return 0, err
	}
	if ni.plan {
		if err := startPlanning(ctx, tx, n); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// startPlanning moves item n to planning with the planner due.
func startPlanning(ctx context.Context, tx *sql.Tx, n int64) error {
	if err := Move(ctx, tx, n, EventPlan); err != nil {
		return err
	}
	return setDue(ctx, tx, n, StepPlanner)
}

// setDue makes step the next step of item n; "" for none.
func setDue(ctx context.Context, tx *sql.Tx, n int64, step Step) error {
	_, err := tx.ExecContext(ctx, `UPDATE outpost_items SET step_due = ? WHERE number = ?`, string(step), n)
	return err
}

// addNotice adds a notice of Outpost to item n's thread.
func addNotice(ctx context.Context, tx *sql.Tx, n int64, notice string) error {
	id := uuid.NewString()
	if _, err := tx.ExecContext(ctx, `INSERT INTO outpost_item_notices (id, item_number, text, created_at) VALUES (?, ?, ?, ?)`,
		id, n, notice, format(clock.From(ctx)())); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO outpost_item_thread (item_number, type, ref_id) VALUES (?, 'notice', ?)`, n, id)
	return err
}

// AddNotice adds a notice of Outpost to item n's thread, in a transaction
// of its own.
func AddNotice(ctx context.Context, db *sql.DB, n int64, notice string) error {
	return events.WithTx(ctx, db, func(tx *sql.Tx) error { return addNotice(ctx, tx, n, notice) })
}

// answerItem answers item n's view with the status.
func (h *Handlers) answerItem(c echo.Context, status int, n int64) error {
	ctx := c.Request().Context()
	it, err := Load(ctx, h.DB.SqlDB, n)
	if err != nil {
		return answer(err)
	}
	return c.JSON(status, view(ctx, h.DB.SqlDB, it))
}

// get serves GET /items/:n.
func (h *Handlers) get(c echo.Context) error {
	n, err := number(c)
	if err != nil {
		return err
	}
	return h.answerItem(c, http.StatusOK, n)
}

// list serves GET /items, newest first, filtered by state, workspace (id
// or name) and mine.
func (h *Handlers) list(c echo.Context) error {
	ctx := c.Request().Context()
	where := []string{"1 = 1"}
	var args []any
	if state := c.QueryParam("state"); state != "" {
		if !slices.Contains(States, state) {
			return bad(msgUnknownState(state))
		}
		where, args = append(where, "i.state = ?"), append(args, state)
	}
	if ws := c.QueryParam("workspace"); ws != "" {
		where, args = append(where, "(w.id = ? OR w.name = ?)"), append(args, ws, ws)
	}
	if mine, _ := strconv.ParseBool(c.QueryParam("mine")); mine {
		info := apikit.GetAuthInfo(c)
		me := ""
		if info != nil {
			me = info.UserID
		}
		where, args = append(where, "i.owner_id = ?"), append(args, me)
	}
	rows, err := h.DB.SqlDB.QueryContext(ctx, `SELECT i.number FROM outpost_items i JOIN outpost_workspaces w ON w.id = i.workspace_id
		WHERE `+strings.Join(where, " AND ")+` ORDER BY i.number DESC`, args...)
	if err != nil {
		return err
	}
	var numbers []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		numbers = append(numbers, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	out := []View{}
	for _, n := range numbers {
		it, err := Load(ctx, h.DB.SqlDB, n)
		if err != nil {
			return err
		}
		out = append(out, view(ctx, h.DB.SqlDB, it))
	}
	return c.JSON(http.StatusOK, map[string][]View{"items": out})
}

// ownerOrAdmin loads item n for an act of its owner or an Admin: 404, or
// 403 MsgOwnerOrAdmin for anyone else.
func (h *Handlers) ownerOrAdmin(c echo.Context, me caller) (Item, error) {
	n, err := number(c)
	if err != nil {
		return Item{}, err
	}
	it, err := Load(c.Request().Context(), h.DB.SqlDB, n)
	if err != nil {
		return Item{}, answer(err)
	}
	if it.OwnerID != me.ID && !me.Admin {
		return Item{}, echo.NewHTTPError(http.StatusForbidden, MsgOwnerOrAdmin)
	}
	return it, nil
}

// act serves an owner's or Admin's move of an item by the event, noted as
// "<did> by <username>": pause, resume, abandon and give-back.
func (h *Handlers) act(event, did string) echo.HandlerFunc {
	return func(c echo.Context) error {
		me, err := h.callerOf(c)
		if err != nil {
			return err
		}
		it, err := h.ownerOrAdmin(c, me)
		if err != nil {
			return err
		}
		ctx := c.Request().Context()
		err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
			if event == EventAbandon {
				if err := landedOrLanding(ctx, tx, it.Number); err != nil {
					return err
				}
			}
			move := Move
			if event == EventAbandon {
				move = func(ctx context.Context, tx *sql.Tx, n int64, _ string) error { return Abandon(ctx, tx, n, me.ID) }
			}
			if err := move(ctx, tx, it.Number, event); err != nil {
				return err
			}
			if event == EventAbandon {
				if err := asks.CancelForItem(ctx, tx, Ref(it.Number)); err != nil {
					return err
				}
			}
			if event == EventGiveBack {
				if err := h.givenBack(ctx, tx, it); err != nil {
					return err
				}
				if err := recordOn(ctx, tx, it.Number, audit.ActorFrom(c), ActionGiveBack); err != nil {
					return err
				}
			}
			return addNotice(ctx, tx, it.Number, did+" by "+me.Username)
		})
		if err != nil {
			return answer(err)
		}
		switch event {
		case EventAbandon:
			h.stopSession(it.Number)
		case EventResume, EventGiveBack:
			h.Wake()
		}
		return h.answerItem(c, http.StatusOK, it.Number)
	}
}

// givenBack has an item given back read its pushed head: while it plans,
// a package that validates there is reviewed, else it plans again; ready,
// implementing or reviewing, its work is counted (givenBackWork).
func (h *Handlers) givenBack(ctx context.Context, tx *sql.Tx, it Item) error {
	if !slices.Contains(stepStates[StepGivenBack], it.State) {
		return nil
	}
	return setDue(ctx, tx, it.Number, StepGivenBack)
}

// patch serves PATCH /items/:n {owner, mode}: mode must be full; an Admin
// gives the item to another member while no session of it runs.
func (h *Handlers) patch(c echo.Context) error {
	me, err := h.callerOf(c)
	if err != nil {
		return err
	}
	n, err := number(c)
	if err != nil {
		return err
	}
	f, err := fields(c)
	if err != nil {
		return err
	}
	if mode, present, ok := text(f, "mode"); present && (!ok || mode != "full") {
		return bad(MsgFullModeOnly)
	}
	ctx := c.Request().Context()
	if _, err := Load(ctx, h.DB.SqlDB, n); err != nil {
		return answer(err)
	}
	owner, present, ok := text(f, "owner")
	if !present {
		return h.answerItem(c, http.StatusOK, n)
	}
	if !me.Admin {
		return echo.NewHTTPError(http.StatusForbidden, MsgOnlyAdminReassign)
	}
	if !ok {
		return bad(MsgBadOwner)
	}
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		var id, username string
		err := tx.QueryRowContext(ctx, `SELECT u.id, u.username FROM users u JOIN org_members m ON m.user_id = u.id
			WHERE m.org_id = ? AND (u.id = ?2 OR u.username = ?2) ORDER BY u.id = ?2 DESC LIMIT 1`, h.TeamID, owner).Scan(&id, &username)
		if errors.Is(err, sql.ErrNoRows) {
			return bad(MsgBadOwner)
		}
		if err != nil {
			return err
		}
		var from string
		if err := tx.QueryRowContext(ctx, `SELECT owner_id FROM outpost_items WHERE number = ?`, n).Scan(&from); err != nil {
			return err
		}
		var running bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM outpost_item_sessions WHERE item_number = ? AND state = 'running')`, n).
			Scan(&running); err != nil {
			return err
		}
		if running {
			return conflict(MsgSessionRunning)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outpost_items SET owner_id = ?, updated_at = ? WHERE number = ?`,
			id, format(clock.From(ctx)()), n); err != nil {
			return err
		}
		if OnReassign != nil {
			if err := OnReassign(ctx, tx, n, audit.ActorFrom(c)); err != nil {
				return err
			}
		}
		if _, err := events.Publish(ctx, tx, events.Event{Type: EventTypeReassigned, Data: marshal(map[string]any{
			"number": n, "owner": Person{ID: id, Username: username},
		})}); err != nil {
			return err
		}
		if err := audit.Record(ctx, tx, audit.Entry{
			At: clock.From(ctx)(), Actor: audit.ActorFrom(c), Action: ActionReassign, SubjectKind: "item", SubjectID: Ref(n),
			Details: map[string]any{"from": from, "to": id},
		}); err != nil {
			return err
		}
		return addNotice(ctx, tx, n, "reassigned to "+username+" by "+me.Username)
	})
	if err != nil {
		return err
	}
	return h.answerItem(c, http.StatusOK, n)
}

// postNote serves POST /items/:n/notes {text}: a member's note for the
// item's next session.
func (h *Handlers) postNote(c echo.Context) error {
	me, err := h.callerOf(c)
	if err != nil {
		return err
	}
	if me.ID == "" {
		return echo.NewHTTPError(http.StatusForbidden, team.MsgAdminTokenNotPerson)
	}
	n, err := number(c)
	if err != nil {
		return err
	}
	f, err := fields(c)
	if err != nil {
		return err
	}
	body, _, ok := text(f, "text")
	if !ok || !notes.ValidText(body) {
		return bad(notes.MsgBadText)
	}
	ctx := c.Request().Context()
	if _, err := Load(ctx, h.DB.SqlDB, n); err != nil {
		return answer(err)
	}
	var note notes.Note
	err = events.WithTx(ctx, h.DB.SqlDB, func(tx *sql.Tx) error {
		var err error
		if note, err = notes.Add(ctx, tx, notes.Subject{Kind: notes.KindItem, Ref: Ref(n)}, me.ID, body, clock.From(ctx)()); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO outpost_item_thread (item_number, type, ref_id) VALUES (?, 'note', ?)`, n, note.ID)
		return err
	})
	if err != nil {
		return err
	}
	return c.JSON(http.StatusCreated, note)
}

// ThreadEntry is one entry of an item's thread: a notice of Outpost or a
// member's note.
type ThreadEntry struct {
	Type      string  `json:"type"`
	ID        string  `json:"id"`
	Text      string  `json:"text"`
	Author    *Person `json:"author,omitempty"`
	State     string  `json:"state,omitempty"`
	CreatedAt string  `json:"created_at"`
}

// thread serves GET /items/:n/thread: the item's notices and notes in the
// order they were added.
func (h *Handlers) thread(c echo.Context) error {
	n, err := number(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	if _, err := Load(ctx, h.DB.SqlDB, n); err != nil {
		return answer(err)
	}
	rows, err := h.DB.SqlDB.QueryContext(ctx, `SELECT t.type, t.ref_id,
		COALESCE(n.text, o.text, ''), COALESCE(n.created_at, o.created_at, ''), COALESCE(o.author_id, ''),
		COALESCE(u.username, ''), COALESCE(o.state, '')
		FROM outpost_item_thread t
		LEFT JOIN outpost_item_notices n ON t.type = 'notice' AND n.id = t.ref_id
		LEFT JOIN outpost_notes o ON t.type = 'note' AND o.id = t.ref_id
		LEFT JOIN users u ON u.id = o.author_id
		WHERE t.item_number = ? ORDER BY t.id`, n)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []ThreadEntry{}
	for rows.Next() {
		var e ThreadEntry
		var author, username string
		if err := rows.Scan(&e.Type, &e.ID, &e.Text, &e.CreatedAt, &author, &username, &e.State); err != nil {
			return err
		}
		if e.Type == "note" {
			e.Author = &Person{ID: author, Username: username}
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string][]ThreadEntry{"entries": out})
}

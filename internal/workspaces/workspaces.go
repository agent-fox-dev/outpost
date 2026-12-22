// Package workspaces registers the repositories agent work happens in and
// serves them. A workspace is stored only once its repository passed four
// checks on its hub and the container engine, in order: reachable,
// default_branch, health and policy. Its hub credential is sealed by the
// vault and never answered.
package workspaces

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/team"
	"github.com/agent-fox-dev/outpost/internal/vault"
)

// MsgNotFound is the answer for a workspace reference that names no
// workspace, by id or by name.
const MsgNotFound = "workspace not found"

// The states of a workspace.
const (
	StateGreen = "green"
	StateRed   = "red"
	StateHeld  = "held"
)

// The reasons a workspace gives for its work items.
const (
	// ReasonWeakPolicy is why a GitHub workspace whose branch protection
	// lacks Outpost's checks accepts no work items.
	ReasonWeakPolicy = "branch protection does not require Outpost's checks"
	// ReasonWeakPolicyAccepted is the items_reason of a GitHub workspace
	// whose weak policy an Admin accepted.
	ReasonWeakPolicyAccepted = "an Admin accepted the weak policy"
)

// WarnNoProtectedPath is the warning of a workspace without a protected
// path.
const WarnNoProtectedPath = "every change lands without a person: no path is protected"

// Handlers serves the workspace endpoints.
type Handlers struct {
	DB *apikit.DB
	// Vault seals and opens the hubs' credentials.
	Vault *vault.Vault
	// Engine runs the health check's containers.
	Engine engine.Engine
	// OpenHub opens a workspace's hub; nil means hub.Open.
	OpenHub func(hub.Spec) (hub.Hub, error)
	TeamID  string
}

// Register mounts the workspace endpoints under /workspaces of the API
// group, behind the team's membership check. Reads need team:read of a
// personal access token; writes need workspaces:admin and the Admin role.
// Every route's :ref names a workspace by id, else by name.
func (h *Handlers) Register(api *echo.Group) {
	g := api.Group("/workspaces", team.RequireMember(h.DB.SqlDB, h.TeamID))
	g.POST("", h.write(h.register))
	g.GET("", h.read(h.list))
	g.GET("/:ref", h.read(h.get))
	g.PATCH("/:ref", h.write(h.change))
	g.POST("/:ref/recheck", h.write(h.recheck))
	g.GET("/:ref/issues", h.read(h.issues))
	g.POST("/:ref/protected", h.write(h.protect))
	g.DELETE("/:ref/protected", h.write(h.unprotect))
}

// read wraps a reading handler with the scope check team:read.
func (h *Handlers) read(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if err := apikit.RequirePermission(c, "team", "read"); err != nil {
			return err
		}
		return next(c)
	}
}

// write wraps a writing handler with the scope check workspaces:admin,
// then the Admin role.
func (h *Handlers) write(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if err := apikit.RequirePermission(c, "workspaces", "admin"); err != nil {
			return err
		}
		if err := team.RequireAdminRole(c, h.DB.SqlDB); err != nil {
			return err
		}
		return next(c)
	}
}

// openHub opens the hub of spec through OpenHub, or hub.Open.
func (h *Handlers) openHub(spec hub.Spec) (hub.Hub, error) {
	if h.OpenHub != nil {
		return h.OpenHub(spec)
	}
	return hub.Open(spec)
}

// Model is the model a role of the workspace's sessions runs, and its
// provider when it names one.
type Model struct {
	Model    string `json:"model"`
	Provider string `json:"provider,omitempty"`
}

// ProtectedPath is a path rule of a workspace: one Outpost wrote (origin
// "outpost") or, on Parley, one of the hub's own (origin "hub", named by
// Rule).
type ProtectedPath struct {
	ID         string  `json:"id"`
	Glob       string  `json:"glob"`
	ApproverID *string `json:"approver_id"`
	Block      bool    `json:"block"`
	Origin     string  `json:"origin"`
	Rule       string  `json:"rule,omitempty"`
}

// View is a workspace as the API answers it. It never holds the
// credential.
type View struct {
	ID             string                    `json:"id"`
	Name           string                    `json:"name"`
	Hub            string                    `json:"hub"`
	Repo           string                    `json:"repo"`
	HubURL         string                    `json:"hub_url"`
	DefaultBranch  string                    `json:"default_branch"`
	HealthCommand  string                    `json:"health_command"`
	HealthTimeoutS int                       `json:"health_timeout_s"`
	Image          string                    `json:"image"`
	State          string                    `json:"state"`
	StateReason    string                    `json:"state_reason"`
	Guarantee      string                    `json:"guarantee"`
	ItemsAllowed   bool                      `json:"items_allowed"`
	ItemsReason    string                    `json:"items_reason"`
	WeakPolicy     bool                      `json:"weak_policy"`
	RequiredChecks []string                  `json:"required_checks"`
	Capabilities   map[string]hub.Capability `json:"capabilities"`
	PolicyAdvice   string                    `json:"policy_advice"`
	ProtectedPaths []ProtectedPath           `json:"protected_paths"`
	Models         map[string]Model          `json:"models"`
	Paused         bool                      `json:"paused"`
	AllowedHosts   []string                  `json:"allowed_hosts"`
	Warnings       []string                  `json:"warnings"`
	Spec           SpecView                  `json:"spec"`
}

// SpecView is a workspace's spec as the API answers it: whether its
// default branch holds .specs/, the version of speca its image holds (null
// when it holds none, or none could be read), whether Outpost supports
// it, and the problem the last probe or item session found.
type SpecView struct {
	Root      bool    `json:"root"`
	Version   *string `json:"version"`
	Supported bool    `json:"supported"`
	Problem   string  `json:"problem"`
}

// Spec is a workspace's spec as stored; Version is "" for none.
type Spec struct {
	Root      bool
	Version   string
	Supported bool
	Problem   string
}

// view is the spec as the API answers it.
func (s Spec) view() SpecView {
	v := SpecView{Root: s.Root, Supported: s.Supported, Problem: s.Problem}
	if s.Version != "" {
		version := s.Version
		v.Version = &version
	}
	return v
}

// workspace is a stored workspace.
type workspace struct {
	ID             string
	Name           string
	Hub            string
	Repo           string
	HubURL         string
	CredentialUser string
	DefaultBranch  string
	HealthCommand  string
	HealthTimeoutS int
	Image          string
	// Credential is the sealed credential, nil when there is none.
	Credential   []byte
	ItemsAllowed bool
	ItemsReason  string
	WeakPolicy   bool
	State        string
	StateReason  string
	Models       map[string]Model
	Paused       bool
	// AllowedHosts are the hosts an Admin allows the tasks to reach.
	AllowedHosts []string
	// HubRules are the paths of the hub's own policy, as last read.
	HubRules []ProtectedPath
	// Spec is what the last spec probe found.
	Spec Spec
	// HealthySHA is the last head of the default branch the health
	// command passed on; LandingItem the item whose landing the
	// workspace holds, 0 for none.
	HealthySHA  string
	LandingItem int64
}

// columns are the columns a workspace is read from, in the order scan
// takes them.
const columns = `id, name, hub, repo, hub_url, credential_user, default_branch, health_command,
	health_timeout_s, image, credential, items_allowed, items_reason, weak_policy, state,
	state_reason, models, paused, hub_rules, allowed_hosts, spec_root, spec_version, spec_supported, spec_problem,
	healthy_sha, COALESCE(landing_item, 0)`

type scanner interface{ Scan(dest ...any) error }

// scan reads a workspace of the columns.
func scan(row scanner) (*workspace, error) {
	var w workspace
	var models, hubRules, hosts string
	if err := row.Scan(&w.ID, &w.Name, &w.Hub, &w.Repo, &w.HubURL, &w.CredentialUser, &w.DefaultBranch,
		&w.HealthCommand, &w.HealthTimeoutS, &w.Image, &w.Credential, &w.ItemsAllowed, &w.ItemsReason,
		&w.WeakPolicy, &w.State, &w.StateReason, &models, &w.Paused, &hubRules, &hosts,
		&w.Spec.Root, &w.Spec.Version, &w.Spec.Supported, &w.Spec.Problem, &w.HealthySHA, &w.LandingItem); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(hosts), &w.AllowedHosts); err != nil || w.AllowedHosts == nil {
		w.AllowedHosts = []string{}
	}
	if err := json.Unmarshal([]byte(hubRules), &w.HubRules); err != nil {
		return nil, fmt.Errorf("reading the hub rules of workspace %s: %w", w.ID, err)
	}
	if err := json.Unmarshal([]byte(models), &w.Models); err != nil {
		return nil, fmt.Errorf("reading the models of workspace %s: %w", w.ID, err)
	}
	if w.Models == nil {
		w.Models = map[string]Model{}
	}
	return &w, nil
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// byRef selects the workspace a ref names, by id, else by name; the
// columns selected come first.
const byRef = ` FROM outpost_workspaces WHERE id = ?1 OR name = ?1 ORDER BY id = ?1 DESC LIMIT 1`

// containers is the engine the health checks run on: Engine, else one
// whose every call is unreachable.
func (h *Handlers) containers() engine.Engine {
	if h.Engine == nil {
		return engine.Unavailable
	}
	return h.Engine
}

// find reads the workspace ref names, by id, else by name; none answers
// 404 MsgNotFound.
func find(ctx context.Context, q rowQuerier, ref string) (*workspace, error) {
	w, err := scan(q.QueryRowContext(ctx, `SELECT `+columns+byRef, ref))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, echo.NewHTTPError(http.StatusNotFound, MsgNotFound)
	}
	return w, err
}

// spec is the hub spec of the workspace, with its credential opened by the
// vault, or none when credential is false.
func (h *Handlers) spec(w *workspace, credential bool) (hub.Spec, error) {
	s := hub.Spec{Kind: w.Hub, Repo: w.Repo, HubURL: w.HubURL, CredentialUser: w.CredentialUser, DefaultBranch: w.DefaultBranch}
	if credential && len(w.Credential) > 0 {
		opened, err := h.Vault.Open(w.Credential)
		if err != nil {
			return hub.Spec{}, fmt.Errorf("opening the credential of workspace %s: %w", w.Name, err)
		}
		s.Credential = opened
	}
	return s, nil
}

// view is the workspace as the API answers it, read with q. The guarantee
// and the capabilities are those of its kind of hub, and its protected
// paths are those stored: the hub is not asked for any of them. The
// warning line is answered only when no path is protected.
func (h *Handlers) view(ctx context.Context, q querier, w *workspace) (View, error) {
	spec, err := h.spec(w, false)
	if err != nil {
		return View{}, err
	}
	hb, err := h.openHub(spec)
	if err != nil {
		return View{}, fmt.Errorf("opening the hub of workspace %s: %w", w.Name, err)
	}
	paths, err := protectedPaths(ctx, q, w)
	if err != nil {
		return View{}, err
	}
	v := View{
		ID: w.ID, Name: w.Name, Hub: w.Hub, Repo: w.Repo, HubURL: w.HubURL,
		DefaultBranch: w.DefaultBranch, HealthCommand: w.HealthCommand, HealthTimeoutS: w.HealthTimeoutS,
		Image: w.Image, State: w.State, StateReason: w.StateReason, Guarantee: hb.Guarantee(),
		ItemsAllowed: w.ItemsAllowed, ItemsReason: w.ItemsReason, WeakPolicy: w.WeakPolicy,
		RequiredChecks: requiredChecks(w), Capabilities: hb.Capabilities(), PolicyAdvice: policyAdvice(w.Hub),
		ProtectedPaths: paths, Models: w.Models, Paused: w.Paused, Warnings: []string{}, AllowedHosts: w.AllowedHosts,
		Spec: w.Spec.view(),
	}
	if len(v.ProtectedPaths) == 0 {
		v.Warnings = append(v.Warnings, WarnNoProtectedPath)
	}
	return v, nil
}

// AdviceGitLab is a GitLab workspace's policy_advice: GitLab outside
// Ultimate cannot require named statuses, but it can refuse a merge
// whose pipeline failed.
const AdviceGitLab = "turn on 'Pipelines must succeed' in the project's merge request settings"

// policyAdvice is what an Admin is advised to set on the hub's side: on
// GitLab AdviceGitLab, "" on every other hub.
func policyAdvice(kind string) string {
	if kind == hub.KindGitLab {
		return AdviceGitLab
	}
	return ""
}

// requiredChecks are the checks the landing policy of the workspace's hub
// is asked to require: Outpost's three on Parley, whose policy must
// require them; on GitHub the three while the branch protection lacks
// them, as the last policy check found, and none once it requires them;
// always the three on GitLab, which cannot require them; none on plain
// Git, whose policy is Outpost's own. A GitHub workspace's
// protection requires them when its work items are allowed without an
// accepted weak policy, which gives a reason.
func requiredChecks(w *workspace) []string {
	switch {
	case w.Hub == hub.KindGit,
		w.Hub == hub.KindGitHub && w.ItemsAllowed && w.ItemsReason == "":
		return []string{}
	}
	return slices.Clone(hub.Checks)
}

// list answers every workspace, ordered by name.
func (h *Handlers) list(c echo.Context) error {
	ctx := c.Request().Context()
	stored, err := h.all(ctx)
	if err != nil {
		return err
	}
	out := []View{}
	for _, w := range stored {
		v, err := h.view(ctx, h.DB.SqlDB, w)
		if err != nil {
			return err
		}
		out = append(out, v)
	}
	return c.JSON(http.StatusOK, map[string][]View{"workspaces": out})
}

// all reads every workspace, ordered by name.
func (h *Handlers) all(ctx context.Context) ([]*workspace, error) {
	rows, err := h.DB.SqlDB.QueryContext(ctx, `SELECT `+columns+` FROM outpost_workspaces ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*workspace
	for rows.Next() {
		w, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// get answers the workspace :ref names.
func (h *Handlers) get(c echo.Context) error {
	ctx := c.Request().Context()
	w, err := find(ctx, h.DB.SqlDB, c.Param("ref"))
	if err != nil {
		return err
	}
	v, err := h.view(ctx, h.DB.SqlDB, w)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, v)
}

// ErrNotFound is AllowItems' error for an id that names no workspace.
var ErrNotFound = errors.New(MsgNotFound)

// AllowItems returns nil when the workspace id accepts work items, and
// otherwise an error whose message is the workspace's items reason;
// ErrNotFound when no workspace has the id.
func AllowItems(ctx context.Context, db *sql.DB, id string) error {
	var allowed bool
	var reason string
	err := db.QueryRowContext(ctx, `SELECT items_allowed, items_reason FROM outpost_workspaces WHERE id = ?`, id).
		Scan(&allowed, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if !allowed {
		return errors.New(reason)
	}
	return nil
}

package workspaces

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
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// The refusals of a registration, checked in this order.
const (
	MsgBadName            = "name must match ^[a-z0-9][a-z0-9-]{0,62}$"
	MsgBadHub             = "hub must be parley, github, gitlab or git"
	MsgRepoRequired       = "repo is required"
	MsgBranchRequired     = "default_branch is required"
	MsgHealthRequired     = "health_command is required"
	MsgBadHealthTimeout   = "health_timeout_s must be 1 to 3600"
	MsgImageRequired      = "image is required"
	MsgHubURLRequired     = "hub_url is required for parley"
	MsgHubURLApplies      = "hub_url applies to parley, github and gitlab"
	MsgHubURLCredential   = "hub_url must not hold a credential; send it as credential"
	MsgRepoCredential     = "repo must not hold a credential; send it as credential"
	MsgBadHubURL          = "hub_url must be an http or https URL"
	MsgBadCredential      = "credential must be a string"
	MsgCredentialUserOnly = "credential_user applies to git"
	MsgBadCredentialUser  = "credential_user must be a non-empty string"
	MsgBadProtected       = "protected must be a list of rules"
	MsgAdoptPolicyOnly    = "adopt_policy applies to parley"
	MsgAcceptWeakOnly     = "accept_weak_policy applies to github and gitlab"
	MsgBadModels          = "models must map planner, implementer or reviewer to {model, provider}"
)

// The refusals of a protected rule, in a registration prefixed
// "protected[<i>]: ".
const (
	MsgApproverOrBlock   = "give either approver or block"
	MsgApproverNotMember = "approver must be a member"
	MsgGlobRequired      = "glob is required"
	MsgBadBlock          = "block must be true or false"
	MsgBadApprover       = "approver must be a member's id"
)

// msgCredentialRequired is the refusal of a registration on a hub that
// needs a credential without one.
func msgCredentialRequired(kind string) string { return "credential is required for " + kind }

// msgBadGlob is the refusal of a glob that is not a valid pattern.
func msgBadGlob(glob string) string { return "glob " + glob + " is not a valid pattern" }

// msgExists is the refusal of a registration whose name is taken.
func msgExists(name string) string { return "workspace " + name + " exists" }

// msgBadFlag is the refusal of a flag that is not a boolean.
func msgBadFlag(key string) string { return key + " must be true or false" }

// DefaultHealthTimeoutS is the health timeout of a registration that gives
// none.
const DefaultHealthTimeoutS = 600

const maxHealthTimeoutS = 3600

// DefaultCredentialUser is the user name of a plain Git credential when the
// registration gives none.
const DefaultCredentialUser = hub.DefaultCredentialUser

// The roles a workspace's models are given for.
var roles = []string{"planner", "implementer", "reviewer"}

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

var hubKinds = []string{hub.KindParley, hub.KindGitHub, hub.KindGitLab, hub.KindGit}

// ProtectRule is a path rule asked for: a glob that waits for the approval
// of the member ApproverID, or that is blocked.
type ProtectRule struct {
	Glob       string
	ApproverID string
	Block      bool
}

// registration is a registration's body, once checked.
type registration struct {
	name, kind, repo, hubURL, credentialUser string
	defaultBranch, healthCommand, image      string
	healthTimeoutS                           int
	credential                               []byte
	protected                                []ProtectRule
	adoptPolicy, acceptWeak                  bool
	models                                   map[string]Model
}

// text reads the string field key: absent or null is "", and ok is false
// only for a value that is not a string.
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

// flag reads the boolean field key: absent or null is false, and ok is
// false only for a value that is not a boolean.
func flag(fields map[string]json.RawMessage, key string) (v, ok bool) {
	raw, found := fields[key]
	if !found || string(raw) == "null" {
		return false, true
	}
	return v, json.Unmarshal(raw, &v) == nil
}

func bad(message string) error { return echo.NewHTTPError(http.StatusBadRequest, message) }

// readRegistration reads the body and checks its fields in order,
// answering 400 on the first that fails. It calls neither a hub nor the
// engine.
func (h *Handlers) readRegistration(c echo.Context) (*registration, error) {
	fields, err := team.ReadObject(c)
	if err != nil {
		return nil, err
	}
	r := &registration{}
	var ok bool
	if r.name, _, ok = text(fields, "name"); !ok || !namePattern.MatchString(r.name) {
		return nil, bad(MsgBadName)
	}
	if r.kind, _, ok = text(fields, "hub"); !ok || !slices.Contains(hubKinds, r.kind) {
		return nil, bad(MsgBadHub)
	}
	for _, f := range []struct {
		key string
		dst *string
		msg string
	}{
		{"repo", &r.repo, MsgRepoRequired},
		{"default_branch", &r.defaultBranch, MsgBranchRequired},
		{"health_command", &r.healthCommand, MsgHealthRequired},
	} {
		if *f.dst, _, ok = text(fields, f.key); !ok || strings.TrimSpace(*f.dst) == "" {
			return nil, bad(f.msg)
		}
	}
	if holdsCredential(r.repo) {
		return nil, bad(MsgRepoCredential)
	}
	r.healthTimeoutS = DefaultHealthTimeoutS
	if raw, found := fields["health_timeout_s"]; found && string(raw) != "null" {
		if json.Unmarshal(raw, &r.healthTimeoutS) != nil || r.healthTimeoutS < 1 || r.healthTimeoutS > maxHealthTimeoutS {
			return nil, bad(MsgBadHealthTimeout)
		}
	}
	if r.image, _, ok = text(fields, "image"); !ok || strings.TrimSpace(r.image) == "" {
		return nil, bad(MsgImageRequired)
	}
	if err := r.readHubURL(fields); err != nil {
		return nil, err
	}
	if err := r.readCredential(fields); err != nil {
		return nil, err
	}
	if err := h.readProtected(c.Request().Context(), fields, r); err != nil {
		return nil, err
	}
	if r.adoptPolicy, ok = flag(fields, "adopt_policy"); !ok {
		return nil, bad(msgBadFlag("adopt_policy"))
	} else if r.adoptPolicy && r.kind != hub.KindParley {
		return nil, bad(MsgAdoptPolicyOnly)
	}
	if r.acceptWeak, ok = flag(fields, "accept_weak_policy"); !ok {
		return nil, bad(msgBadFlag("accept_weak_policy"))
	} else if r.acceptWeak && r.kind != hub.KindGitHub && r.kind != hub.KindGitLab {
		return nil, bad(MsgAcceptWeakOnly)
	}
	if r.models, err = readModels(fields["models"]); err != nil {
		return nil, err
	}
	return r, nil
}

// readHubURL reads hub_url: required for Parley, the API base URL by
// default for GitHub and GitLab, refused for plain Git.
func (r *registration) readHubURL(fields map[string]json.RawMessage) error {
	v, present, ok := text(fields, "hub_url")
	switch r.kind {
	case hub.KindGit:
		if present && (!ok || v != "") {
			return bad(MsgHubURLApplies)
		}
		return nil
	case hub.KindParley:
		if !ok || v == "" {
			return bad(MsgHubURLRequired)
		}
	case hub.KindGitHub:
		if !ok {
			return bad(MsgBadHubURL)
		}
		if v == "" {
			v = hub.DefaultGitHubURL
		}
	case hub.KindGitLab:
		if !ok {
			return bad(MsgBadHubURL)
		}
		if v == "" {
			v = hub.DefaultGitLabURL
		}
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return bad(MsgBadHubURL)
	}
	if u.User != nil {
		return bad(MsgHubURLCredential)
	}
	r.hubURL = v
	return nil
}

// holdsCredential reports whether the URL repo holds a credential: any
// user of an http or https URL, which Git sends as a token, or a password.
// A credential sent in a URL would be stored and shown unsealed.
func holdsCredential(repo string) bool {
	u, err := url.Parse(repo)
	if err != nil || u.User == nil {
		return false
	}
	_, password := u.User.Password()
	return password || u.Scheme == "http" || u.Scheme == "https"
}

// readCredential reads the credential, required on Parley and GitHub, and
// credential_user, which only plain Git takes.
func (r *registration) readCredential(fields map[string]json.RawMessage) error {
	v, _, ok := text(fields, "credential")
	if r.kind != hub.KindGit && (!ok || v == "") {
		return bad(msgCredentialRequired(r.kind))
	}
	if !ok {
		return bad(MsgBadCredential)
	}
	if v != "" {
		r.credential = []byte(v)
	}
	user, present, ok := text(fields, "credential_user")
	if present && r.kind != hub.KindGit {
		return bad(MsgCredentialUserOnly)
	}
	if r.kind == hub.KindGit {
		if present && (!ok || user == "") {
			return bad(MsgBadCredentialUser)
		}
		if user == "" {
			user = DefaultCredentialUser
		}
		r.credentialUser = user
	}
	return nil
}

// readProtected reads the protected rules, answering the first that fails
// prefixed "protected[<i>]: "; a glob given twice is refused like a glob
// already protected.
func (h *Handlers) readProtected(ctx context.Context, fields map[string]json.RawMessage, r *registration) error {
	raw, found := fields["protected"]
	if !found || string(raw) == "null" {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return bad(MsgBadProtected)
	}
	for i, item := range items {
		var rule map[string]json.RawMessage
		if json.Unmarshal(item, &rule) != nil || rule == nil {
			return bad(fmt.Sprintf("protected[%d]: %s", i, team.MsgBadBody))
		}
		p, err := h.readProtectRule(ctx, rule)
		if err != nil {
			var he *echo.HTTPError
			if errors.As(err, &he) {
				return echo.NewHTTPError(he.Code, fmt.Sprintf("protected[%d]: %v", i, he.Message))
			}
			return err
		}
		if slices.ContainsFunc(r.protected, func(q ProtectRule) bool { return q.Glob == p.Glob }) {
			return echo.NewHTTPError(http.StatusConflict, fmt.Sprintf("protected[%d]: %s", i, msgAlreadyProtected(p.Glob)))
		}
		r.protected = append(r.protected, p)
	}
	return nil
}

// readProtectRule checks a protected rule: exactly one of approver and
// block, the approver a member of the team, then the glob, present and a
// valid pattern. A refusal is a 400 *echo.HTTPError.
func (h *Handlers) readProtectRule(ctx context.Context, fields map[string]json.RawMessage) (ProtectRule, error) {
	var p ProtectRule
	approver, _, ok := text(fields, "approver")
	if !ok {
		return p, bad(MsgBadApprover)
	}
	block, ok := flag(fields, "block")
	if !ok {
		return p, bad(MsgBadBlock)
	}
	if (approver == "") == !block {
		return p, bad(MsgApproverOrBlock)
	}
	if approver != "" {
		member, err := team.IsMember(ctx, h.DB.SqlDB, h.TeamID, approver)
		if err != nil {
			return p, err
		}
		if !member {
			return p, bad(MsgApproverNotMember)
		}
	}
	glob, _, ok := text(fields, "glob")
	if !ok || glob == "" {
		return p, bad(MsgGlobRequired)
	}
	if !validPattern(glob) {
		return p, bad(msgBadGlob(glob))
	}
	return ProtectRule{Glob: glob, ApproverID: approver, Block: block}, nil
}

// validPattern reports whether glob is a valid pattern of
// github.com/bmatcuk/doublestar/v4.
func validPattern(glob string) bool { return doublestar.ValidatePattern(glob) }

// readModels reads a models object: each of the roles to {model of 1 to
// 128 characters, provider of 1 to 64 characters or absent}; a role set to
// null is left out.
func readModels(raw json.RawMessage) (map[string]Model, error) {
	models := map[string]Model{}
	if raw == nil || string(raw) == "null" {
		return models, nil
	}
	changes, err := readModelChanges(raw)
	if err != nil {
		return nil, err
	}
	for role, m := range changes {
		if m != nil {
			models[role] = *m
		}
	}
	return models, nil
}

// modelsByRole reads the roles of a models object. An unknown role is
// refused first, the first of them in sort order.
func modelsByRole(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var byRole map[string]json.RawMessage
	if json.Unmarshal(raw, &byRole) != nil || byRole == nil {
		return nil, bad(MsgBadModels)
	}
	var unknown []string
	for role := range byRole {
		if !slices.Contains(roles, role) {
			unknown = append(unknown, role)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return nil, bad(msgUnknownRole(unknown[0]))
	}
	return byRole, nil
}

// readModel reads the model of one role: {model of 1 to 128 characters,
// provider of 1 to 64 characters or absent}.
func readModel(role string, raw json.RawMessage) (Model, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return Model{}, bad(MsgBadModels)
	}
	model, _, ok := text(fields, "model")
	if n := utf8.RuneCountInString(model); !ok || n < 1 || n > 128 {
		return Model{}, bad("models." + role + ".model must be 1 to 128 characters")
	}
	provider, present, ok := text(fields, "provider")
	if n := utf8.RuneCountInString(provider); present && (!ok || n < 1 || n > 64) {
		return Model{}, bad("models." + role + ".provider must be 1 to 64 characters")
	}
	return Model{Model: model, Provider: provider}, nil
}

// register serves POST /workspaces: it checks the body, refuses a name
// that is taken, runs the four checks, and only when they pass writes the
// protected rules into the policy of a Parley hub, stores the workspace
// with its credential sealed, its protected rules and the hub's own rules
// the policy check read, and answers it. A rule the hub refuses stores
// nothing, and the rules already written are removed from the hub; an
// adopted policy is kept.
func (h *Handlers) register(c echo.Context) error {
	ctx := c.Request().Context()
	r, err := h.readRegistration(c)
	if err != nil {
		return err
	}
	var taken bool
	if err := h.DB.SqlDB.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM outpost_workspaces WHERE name = ?)`, r.name).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return echo.NewHTTPError(http.StatusConflict, msgExists(r.name))
	}
	opened, err := h.openHub(hub.Spec{
		Kind: r.kind, Repo: r.repo, HubURL: r.hubURL, Credential: r.credential,
		CredentialUser: r.credentialUser, DefaultBranch: r.defaultBranch,
	})
	if err != nil {
		return bad(err.Error())
	}
	hb := watchPolicy(opened)

	t := target{
		hub: hb, kind: r.kind, defaultBranch: r.defaultBranch, image: r.image,
		healthCommand: r.healthCommand, healthTimeout: time.Duration(r.healthTimeoutS) * time.Second,
		adoptPolicy: r.adoptPolicy, acceptWeak: r.acceptWeak,
	}
	items, head, err := runChecks(ctx, h.containers(), t)
	if err != nil {
		return answerCheck(err)
	}
	spec, err := probeSpec(ctx, h.containers(), t)
	if err != nil {
		return answerCheck(err)
	}
	pol, _ := hb.last()
	hubRules, err := json.Marshal(hubPaths(r.kind, pol))
	if err != nil {
		return err
	}

	// The hub accepts the rules before they are stored.
	ruleIDs, written, err := writeRules(ctx, hb, r)
	if err != nil {
		return answerHub(err)
	}

	id, err := h.insert(c, r, items, spec, hubRules, ruleIDs, head)
	if err != nil {
		removeRules(ctx, hb, written)
		return err
	}
	w, err := find(ctx, h.DB.SqlDB, id)
	if err != nil {
		return err
	}
	v, err := h.view(ctx, h.DB.SqlDB, w)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusCreated, v)
}

// insert stores the registered workspace, with its credential sealed, its
// protected rules under ids and the hub's own rules, in one transaction
// that holds while the caller is still an Admin, with what the spec probe
// found and the head its health check passed on, and answers its id. A
// name taken meanwhile answers 409.
func (h *Handlers) insert(c echo.Context, r *registration, items itemsPolicy, spec Spec, hubRules []byte, ruleIDs []string, head string) (string, error) {
	ctx := c.Request().Context()
	var sealed []byte
	if len(r.credential) > 0 {
		var err error
		if sealed, err = h.Vault.Seal(r.credential); err != nil {
			return "", err
		}
	}
	models, err := json.Marshal(r.models)
	if err != nil {
		return "", err
	}
	by := createdBy(c)
	id := uuid.NewString()
	return id, h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if err := team.StillAdmin(c, tx, h.TeamID); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO outpost_workspaces (id, name, hub, repo, hub_url, credential_user, default_branch,
			   health_command, health_timeout_s, image, credential, items_allowed, items_reason, weak_policy,
			   state, state_reason, models, paused, hub_rules, created_at, created_by, healthy_sha)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, 0, ?, ?, ?, ?)
			 ON CONFLICT (name) DO NOTHING`,
			id, r.name, r.kind, r.repo, r.hubURL, r.credentialUser, r.defaultBranch,
			r.healthCommand, r.healthTimeoutS, r.image, sealed, items.allowed, items.reason, items.weakPolicy,
			StateGreen, string(models), string(hubRules), time.Now().UTC().Format(audit.TimeLayout), by, head,
		)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return echo.NewHTTPError(http.StatusConflict, msgExists(r.name))
		}
		if err := storeSpec(ctx, tx, id, spec); err != nil {
			return err
		}
		for i, p := range r.protected {
			if _, err := insertProtected(ctx, tx, ruleIDs[i], id, p, by); err != nil {
				return err
			}
		}
		if items.weakPolicy {
			return audit.Record(ctx, tx, audit.Entry{
				Actor:       audit.ActorFrom(c),
				Action:      audit.ActionWorkspaceAcceptWeakPolicy,
				SubjectKind: audit.SubjectWorkspace,
				SubjectID:   id,
				Details:     map[string]any{"name": r.name},
			})
		}
		return nil
	})
}

// writeRules gives each protected rule of the registration its id and,
// on a Parley hub, writes it into the hub's policy, answering the names
// written. A rule the hub refuses removes those already written.
func writeRules(ctx context.Context, hb hub.Hub, r *registration) (ids, written []string, err error) {
	ids = make([]string, len(r.protected))
	for i, p := range r.protected {
		ids[i] = uuid.NewString()
		if r.kind != hub.KindParley {
			continue
		}
		rule := hubRule(ids[i], p)
		if err := hb.WriteRule(ctx, rule); err != nil {
			removeRules(ctx, hb, written)
			return nil, nil, err
		}
		written = append(written, rule.Name)
	}
	return ids, written, nil
}

// answerCheck answers the error of the checks: a GitLab project whose
// clone URL differs from the derived one 400 with that message alone, a
// failed check 400 with its message, a hub or the engine that does not
// answer 503 with its message ("hub <name> unreachable: <reason>",
// "container engine unreachable: <reason>").
func answerCheck(err error) error {
	var ce *CheckError
	var cu *hub.CloneURLError
	switch {
	case errors.As(err, &cu):
		return bad(cu.Error())
	case errors.As(err, &ce):
		return bad(ce.Error())
	case errors.Is(err, hub.ErrUnreachable), errors.Is(err, engine.ErrUnreachable):
		return echo.NewHTTPError(http.StatusServiceUnavailable, err.Error())
	}
	return err
}

package workspaces

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/hub"
	"github.com/agent-fox-dev/outpost/internal/team"
)

// The origins of a protected path: a rule Outpost wrote, or a rule of the
// hub's own policy.
const (
	OriginOutpost = "outpost"
	OriginHub     = "hub"
)

// RulePrefix starts the name of every rule Outpost writes into a hub's
// policy: a protected path's rule is RulePrefix followed by its id.
const RulePrefix = "outpost-"

// hubPathPrefix starts the id of a path of the hub's own policy, followed
// by the rule's name.
const hubPathPrefix = "hub:"

// msgAlreadyProtected is the refusal of a glob an Outpost rule of the
// workspace protects already.
func msgAlreadyProtected(glob string) string { return "glob " + glob + " is already protected" }

// msgNoOutpostRule is the refusal of an unprotect of a glob no Outpost rule
// of the workspace protects.
func msgNoOutpostRule(glob string) string { return "no Outpost rule protects " + glob }

// hubRule is the rule of the hub's policy for the protected path id: its
// glob, Outpost's checks with fresh_checks, and block when it is blocked.
func hubRule(id string, p ProtectRule) hub.Rule {
	return hub.Rule{
		Name:    RulePrefix + id,
		Paths:   []string{p.Glob},
		Require: hub.Requirement{Checks: slices.Clone(hub.Checks), FreshChecks: true, Block: p.Block},
	}
}

// hubPaths are the paths of the rules of the policy that Outpost did not
// write, one per path of each rule, on a Parley hub; none on another kind
// of hub, whose policy holds no path rules Outpost reads.
func hubPaths(kind string, p hub.Policy) []ProtectedPath {
	out := []ProtectedPath{}
	if kind != hub.KindParley {
		return out
	}
	for _, r := range p.Rules {
		if strings.HasPrefix(r.Name, RulePrefix) {
			continue
		}
		for _, glob := range r.Paths {
			out = append(out, ProtectedPath{
				ID: hubPathPrefix + r.Name, Glob: glob, Block: r.Require.Block, Origin: OriginHub, Rule: r.Name,
			})
		}
	}
	return out
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// storeHubRules stores the path rules of the hub's own policy p on the
// workspace id of the kind of hub, so that reading the workspace answers
// them without calling the hub. Every handler that reads a workspace's
// policy calls it with what it read.
func storeHubRules(ctx context.Context, ex execer, id, kind string, p hub.Policy) error {
	raw, err := json.Marshal(hubPaths(kind, p))
	if err != nil {
		return err
	}
	_, err = ex.ExecContext(ctx, `UPDATE outpost_workspaces SET hub_rules = ? WHERE id = ?`, string(raw), id)
	return err
}

// policyWatch is a hub that keeps the last policy it read, so that the
// checks' read of the policy can be stored without reading it again.
type policyWatch struct {
	hub.Hub
	mu   sync.Mutex
	read *hub.Policy
}

// watchPolicy wraps hb so that its last policy read is kept.
func watchPolicy(hb hub.Hub) *policyWatch { return &policyWatch{Hub: hb} }

// Policy reads the policy through the hub and keeps it.
func (w *policyWatch) Policy(ctx context.Context) (hub.Policy, error) {
	p, err := w.Hub.Policy(ctx)
	if err == nil {
		w.mu.Lock()
		w.read = &p
		w.mu.Unlock()
	}
	return p, err
}

// last is the last policy read, and whether one was.
func (w *policyWatch) last() (hub.Policy, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.read == nil {
		return hub.Policy{}, false
	}
	return *w.read, true
}

// answerHub answers the error of a call to a hub outside the checks: a hub
// that does not answer 503 "hub <name> unreachable: <reason>", an error
// status of the hub 502 "hub answered <status>: <message>".
func answerHub(err error) error {
	var se *hub.StatusError
	switch {
	case errors.Is(err, hub.ErrUnreachable):
		return echo.NewHTTPError(http.StatusServiceUnavailable, err.Error())
	case errors.As(err, &se):
		return echo.NewHTTPError(http.StatusBadGateway, err.Error())
	}
	return err
}

// removeRules removes the rules named from the hub's policy, after a
// change that wrote them was not stored. It goes on when the request has
// ended, and logs what it could not remove.
func removeRules(ctx context.Context, hb hub.Hub, names []string) {
	ctx = context.WithoutCancel(ctx)
	for _, name := range names {
		if err := hb.RemoveRule(ctx, name); err != nil {
			slog.Warn("removing a rule Outpost wrote into the hub's policy", "hub", hb.Name(), "rule", name, "error", err)
		}
	}
}

// restoreRule writes back into the hub's policy a rule Outpost removed
// from it but could not remove from the store; a hub that refuses is
// logged, since the caller's answer is the store's.
func restoreRule(ctx context.Context, hb hub.Hub, rule hub.Rule) {
	if err := hb.WriteRule(context.WithoutCancel(ctx), rule); err != nil {
		slog.Warn("restoring a rule Outpost removed from the hub's policy", "hub", hb.Name(), "rule", rule.Name, "error", err)
	}
}

// createdBy is the created_by of a row the caller writes: their user id,
// NULL for the admin token.
func createdBy(c echo.Context) any {
	if info := apikit.GetAuthInfo(c); info != nil && info.CredentialType != "admin_token" {
		return info.UserID
	}
	return nil
}

// insertProtected stores the protected path id of the workspace.
func insertProtected(ctx context.Context, ex execer, id, workspaceID string, p ProtectRule, by any) (bool, error) {
	var approver any
	if p.ApproverID != "" {
		approver = p.ApproverID
	}
	res, err := ex.ExecContext(ctx,
		`INSERT INTO outpost_protected_paths (id, workspace_id, glob, approver_id, block, created_at, created_by)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (workspace_id, glob) DO NOTHING`,
		id, workspaceID, p.Glob, approver, p.Block, time.Now().UTC().Format(audit.TimeLayout), by)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// protectedPath is the stored protected path id as the API answers it.
func protectedPath(id string, p ProtectRule) ProtectedPath {
	pp := ProtectedPath{ID: id, Glob: p.Glob, Block: p.Block, Origin: OriginOutpost}
	if p.ApproverID != "" {
		approver := p.ApproverID
		pp.ApproverID = &approver
	}
	return pp
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// protectedPaths are the workspace's protected paths: the rules Outpost
// wrote, in the order they were stored, then the stored paths of the hub's
// own policy. The hub is not called.
func protectedPaths(ctx context.Context, q querier, w *workspace) ([]ProtectedPath, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, glob, approver_id, block FROM outpost_protected_paths WHERE workspace_id = ? ORDER BY created_at, rowid`, w.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProtectedPath{}
	for rows.Next() {
		p := ProtectedPath{Origin: OriginOutpost}
		var approver sql.NullString
		if err := rows.Scan(&p.ID, &p.Glob, &approver, &p.Block); err != nil {
			return nil, err
		}
		if approver.Valid {
			p.ApproverID = &approver.String
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return append(out, w.HubRules...), nil
}

// hubOf opens the hub of the stored workspace with its credential.
func (h *Handlers) hubOf(w *workspace) (hub.Hub, error) {
	spec, err := h.spec(w, true)
	if err != nil {
		return nil, err
	}
	hb, err := h.openHub(spec)
	if err != nil {
		return nil, fmt.Errorf("opening the hub of workspace %s: %w", w.Name, err)
	}
	return hb, nil
}

// protect serves POST /workspaces/:ref/protected: it checks the rule,
// refuses a glob an Outpost rule protects already, writes the rule into
// the policy of a Parley hub, and only once the hub accepted it stores the
// rule and the hub's own rules it read, and answers the rule.
func (h *Handlers) protect(c echo.Context) error {
	ctx := c.Request().Context()
	w, err := find(ctx, h.DB.SqlDB, c.Param("ref"))
	if err != nil {
		return err
	}
	fields, err := team.ReadObject(c)
	if err != nil {
		return err
	}
	p, err := h.readProtectRule(ctx, fields)
	if err != nil {
		return err
	}
	var taken bool
	if err := h.DB.SqlDB.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM outpost_protected_paths WHERE workspace_id = ? AND glob = ?)`, w.ID, p.Glob).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return echo.NewHTTPError(http.StatusConflict, msgAlreadyProtected(p.Glob))
	}

	id := uuid.NewString()
	var hb hub.Hub
	var pol hub.Policy
	if w.Hub == hub.KindParley {
		if hb, err = h.hubOf(w); err != nil {
			return err
		}
		if pol, err = hb.Policy(ctx); err != nil {
			return answerHub(err)
		}
		if err := hb.WriteRule(ctx, hubRule(id, p)); err != nil {
			return answerHub(err)
		}
	}
	err = h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if err := team.StillAdmin(c, tx, h.TeamID); err != nil {
			return err
		}
		stored, err := insertProtected(ctx, tx, id, w.ID, p, createdBy(c))
		if err != nil {
			return err
		}
		if !stored {
			return echo.NewHTTPError(http.StatusConflict, msgAlreadyProtected(p.Glob))
		}
		if hb != nil {
			return storeHubRules(ctx, tx, w.ID, w.Hub, pol)
		}
		return nil
	})
	if err != nil {
		if hb != nil {
			removeRules(ctx, hb, []string{RulePrefix + id})
		}
		return err
	}
	return c.JSON(http.StatusCreated, protectedPath(id, p))
}

// unprotect serves DELETE /workspaces/:ref/protected?glob=: it removes the
// Outpost rule protecting the glob, from the policy of a Parley hub first,
// and stores the hub's own rules it read. A glob no Outpost rule protects
// is refused without calling the hub.
func (h *Handlers) unprotect(c echo.Context) error {
	ctx := c.Request().Context()
	w, err := find(ctx, h.DB.SqlDB, c.Param("ref"))
	if err != nil {
		return err
	}
	glob := c.QueryParam("glob")
	if glob == "" {
		return bad(MsgGlobRequired)
	}
	var (
		id       string
		approver sql.NullString
		rule     = ProtectRule{Glob: glob}
	)
	err = h.DB.SqlDB.QueryRowContext(ctx,
		`SELECT id, approver_id, block FROM outpost_protected_paths WHERE workspace_id = ? AND glob = ?`,
		w.ID, glob).Scan(&id, &approver, &rule.Block)
	rule.ApproverID = approver.String
	if errors.Is(err, sql.ErrNoRows) {
		return echo.NewHTTPError(http.StatusNotFound, msgNoOutpostRule(glob))
	}
	if err != nil {
		return err
	}

	var (
		pol hub.Policy
		hb  hub.Hub
	)
	parley := w.Hub == hub.KindParley
	if parley {
		if hb, err = h.hubOf(w); err != nil {
			return err
		}
		if pol, err = hb.Policy(ctx); err != nil {
			return answerHub(err)
		}
		if err := hb.RemoveRule(ctx, RulePrefix+id); err != nil {
			return answerHub(err)
		}
	}
	err = h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if err := team.StillAdmin(c, tx, h.TeamID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM outpost_protected_paths WHERE id = ?`, id); err != nil {
			return err
		}
		if parley {
			return storeHubRules(ctx, tx, w.ID, w.Hub, pol)
		}
		return nil
	})
	if err != nil {
		if parley {
			// The rule is kept, so the hub's policy holds it again.
			restoreRule(ctx, hb, hubRule(id, rule))
		}
		return err
	}
	return c.NoContent(http.StatusNoContent)
}

// ProtectedPaths are the protected paths of workspace id: the rules
// Outpost wrote, then the stored paths of the hub's own policy.
func ProtectedPaths(ctx context.Context, q interface {
	querier
	rowQuerier
}, id string) ([]ProtectedPath, error) {
	w, err := find(ctx, q, id)
	if err != nil {
		return nil, err
	}
	return protectedPaths(ctx, q, w)
}

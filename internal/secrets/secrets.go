// Package secrets serves members' personal secrets and the team's secrets.
// A value is sealed by the vault before it is stored and is never answered;
// ForSession gives the values a member's session receives.
package secrets

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/team"
	"github.com/agent-fox-dev/outpost/internal/vault"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// The refusals of the secret endpoints.
const (
	MsgBadName        = "name must match ^[A-Z_][A-Z0-9_]{0,63}$"
	MsgBadValue       = "value must be 1 to 65536 bytes"
	MsgSecretNotFound = "secret not found"
	MsgBadWorkspaces  = "workspaces must be a list of workspace ids or names"
)

// msgUnknownWorkspace is the refusal of a team secret naming a workspace
// that is not registered.
func msgUnknownWorkspace(ref string) string { return "unknown workspace " + ref }

// The scopes of a secret: a member's own, or the team's. A team secret's
// owner_id is empty.
const (
	ScopeMember = "member"
	ScopeTeam   = "team"
)

const maxValueBytes = 65536

var namePattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,63}$`)

// Secret is a secret as it is listed: its name and when it was last set,
// never its value.
type Secret struct {
	Name      string `json:"name"`
	UpdatedAt string `json:"updated_at"`
}

// TeamSecret is a team secret as it is listed: a Secret and the ids of the
// workspaces it is limited to, none for every workspace.
type TeamSecret struct {
	Secret
	Workspaces []string `json:"workspaces"`
}

// Handlers serves the personal and team secret endpoints.
type Handlers struct {
	DB     *apikit.DB
	Vault  *vault.Vault
	TeamID string
}

// Register adds the personal secret endpoints to the /me group, which admits
// members' own credentials carrying me:manage, and the team secret endpoints
// to the team's group, every one of them behind the Admin check.
func (h *Handlers) Register(me, teamGroup *echo.Group) {
	db := h.DB.SqlDB
	me.PUT("/secrets/:name", h.setOwn)
	me.GET("/secrets", h.listOwn)
	me.DELETE("/secrets/:name", h.deleteOwn)

	teamGroup.PUT("/secrets/:name", team.AdminOnly(db, h.setTeam))
	teamGroup.GET("/secrets", team.AdminOnly(db, h.listTeam))
	teamGroup.DELETE("/secrets/:name", team.AdminOnly(db, h.deleteTeam))
}

// readValue checks the secret's name, then reads the body's value, and
// answers 400 on the first that fails. It returns the body's fields too.
func readValue(c echo.Context) (name, value string, fields map[string]json.RawMessage, err error) {
	name = c.Param("name")
	if !namePattern.MatchString(name) {
		return "", "", nil, echo.NewHTTPError(http.StatusBadRequest, MsgBadName)
	}
	fields, err = team.ReadObject(c)
	if err != nil {
		return "", "", nil, err
	}
	var v *string
	raw, ok := fields["value"]
	if !ok || json.Unmarshal(raw, &v) != nil || v == nil || len(*v) < 1 || len(*v) > maxValueBytes {
		return "", "", nil, echo.NewHTTPError(http.StatusBadRequest, MsgBadValue)
	}
	return name, *v, fields, nil
}

// readWorkspaces reads the workspaces of a team secret's body: nil when
// the body gives none (or null), which keeps the stored list, else the
// workspace ids or names as given, [] for every workspace.
func readWorkspaces(fields map[string]json.RawMessage) ([]string, error) {
	raw, ok := fields["workspaces"]
	if !ok || string(raw) == "null" {
		return nil, nil
	}
	var refs []string
	if json.Unmarshal(raw, &refs) != nil {
		return nil, echo.NewHTTPError(http.StatusBadRequest, MsgBadWorkspaces)
	}
	if refs == nil {
		refs = []string{}
	}
	return refs, nil
}

// resolveWorkspaces reads the id of each workspace refs names, by id or by
// name, in the order given and each once; a ref naming no workspace answers
// 400 "unknown workspace <ref>".
func resolveWorkspaces(ctx context.Context, tx *sql.Tx, refs []string) ([]string, error) {
	ids := []string{}
	for _, ref := range refs {
		id, err := workspaces.IDOf(ctx, tx, ref)
		if errors.Is(err, workspaces.ErrNotFound) {
			return nil, echo.NewHTTPError(http.StatusBadRequest, msgUnknownWorkspace(ref))
		}
		if err != nil {
			return nil, err
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// set seals the value and stores it under (scope, owner, name) in one
// transaction, replacing the value of an existing secret of that name, and
// audits it in the same transaction; check, when not nil, runs first inside
// it. A team secret's body may give its workspaces, resolved to ids in the
// transaction; without them a new secret is every workspace's and an
// existing one keeps its list.
func (h *Handlers) set(c echo.Context, scope, ownerID string, check func(*sql.Tx) error) error {
	name, value, fields, err := readValue(c)
	if err != nil {
		return err
	}
	var refs []string
	if scope == ScopeTeam {
		if refs, err = readWorkspaces(fields); err != nil {
			return err
		}
	}
	sealed, err := h.Vault.Seal([]byte(value))
	if err != nil {
		return err
	}
	var updatedBy any
	if info := apikit.GetAuthInfo(c); info != nil && info.CredentialType != "admin_token" {
		updatedBy = info.UserID
	}
	ctx := c.Request().Context()
	err = h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if check != nil {
			if err := check(tx); err != nil {
				return err
			}
		}
		ids := []string{}
		if refs != nil {
			var err error
			if ids, err = resolveWorkspaces(ctx, tx, refs); err != nil {
				return err
			}
		}
		list, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO outpost_secrets (id, scope, owner_id, name, sealed, updated_at, updated_by, workspaces)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (scope, owner_id, name) DO UPDATE SET
			   sealed = excluded.sealed, updated_at = excluded.updated_at, updated_by = excluded.updated_by,
			   workspaces = CASE WHEN ? THEN excluded.workspaces ELSE outpost_secrets.workspaces END`,
			uuid.NewString(), scope, ownerID, name, sealed, time.Now().UTC().Format(audit.TimeLayout), updatedBy,
			string(list), refs != nil,
		)
		if err != nil {
			return err
		}
		return record(c, tx, audit.ActionSecretSet, scope, ownerID, name)
	})
	if err != nil {
		return err
	}
	return c.NoContent(http.StatusNoContent)
}

// list answers the secrets of (scope, owner) by name, without their
// values; a team secret with its workspaces.
func (h *Handlers) list(c echo.Context, scope, ownerID string) error {
	rows, err := h.DB.SqlDB.QueryContext(c.Request().Context(),
		`SELECT name, updated_at, workspaces FROM outpost_secrets WHERE scope = ? AND owner_id = ? ORDER BY name`,
		scope, ownerID)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []TeamSecret{}
	for rows.Next() {
		var s TeamSecret
		var list string
		if err := rows.Scan(&s.Name, &s.UpdatedAt, &list); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(list), &s.Workspaces); err != nil {
			return err
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if scope == ScopeTeam {
		return c.JSON(http.StatusOK, map[string][]TeamSecret{"secrets": out})
	}
	own := make([]Secret, len(out))
	for i, s := range out {
		own[i] = s.Secret
	}
	return c.JSON(http.StatusOK, map[string][]Secret{"secrets": own})
}

// remove deletes the secret of (scope, owner) named in the path in one
// transaction, after check when it is not nil, and audits it in the same
// transaction; no such secret answers 404.
func (h *Handlers) remove(c echo.Context, scope, ownerID string, check func(*sql.Tx) error) error {
	ctx := c.Request().Context()
	err := h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if check != nil {
			if err := check(tx); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx,
			`DELETE FROM outpost_secrets WHERE scope = ? AND owner_id = ? AND name = ?`,
			scope, ownerID, c.Param("name"))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return echo.NewHTTPError(http.StatusNotFound, MsgSecretNotFound)
		}
		return record(c, tx, audit.ActionSecretDelete, scope, ownerID, c.Param("name"))
	})
	if err != nil {
		return err
	}
	return c.NoContent(http.StatusNoContent)
}

// record writes the audit entry of a change to a secret: a personal
// secret's subject is "<owner id>:<name>", a team secret's its name. The
// entry never holds the value.
func record(c echo.Context, tx *sql.Tx, action, scope, ownerID, name string) error {
	e := audit.Entry{
		Actor:       audit.ActorFrom(c),
		Action:      action,
		SubjectKind: audit.SubjectTeamSecret,
		SubjectID:   name,
	}
	if scope == ScopeMember {
		e.SubjectKind = audit.SubjectMemberSecret
		e.SubjectID = ownerID + ":" + name
	}
	return audit.Record(c.Request().Context(), tx, e)
}

// stillAdmin repeats the Admin check inside a team secret's transaction.
func (h *Handlers) stillAdmin(c echo.Context) func(*sql.Tx) error {
	return func(tx *sql.Tx) error { return team.StillAdmin(c, tx, h.TeamID) }
}

func (h *Handlers) setOwn(c echo.Context) error {
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	return h.set(c, ScopeMember, me, nil)
}

func (h *Handlers) listOwn(c echo.Context) error {
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	return h.list(c, ScopeMember, me)
}

func (h *Handlers) deleteOwn(c echo.Context) error {
	me, err := team.CallerID(c)
	if err != nil {
		return err
	}
	return h.remove(c, ScopeMember, me, nil)
}

func (h *Handlers) setTeam(c echo.Context) error {
	return h.set(c, ScopeTeam, "", h.stillAdmin(c))
}

func (h *Handlers) listTeam(c echo.Context) error {
	return h.list(c, ScopeTeam, "")
}

func (h *Handlers) deleteTeam(c echo.Context) error {
	return h.remove(c, ScopeTeam, "", h.stillAdmin(c))
}

// Package accounts serves members' agent accounts, the team's API keys and
// the account a member's session would run on. A credential is sealed by the
// vault before it is stored and is never answered.
package accounts

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/team"
	"github.com/agent-fox-dev/outpost/internal/vault"
)

// The refusals of the account and team key endpoints.
const (
	MsgBadBody             = "body must be a JSON object"
	MsgBadAgent            = "agent must be claude-code or codex"
	MsgBadKind             = "kind must be subscription or api_key"
	MsgBadName             = "name must be 1 to 64 characters"
	MsgBadCredential       = "credential must be 1 to 16384 bytes"
	MsgTeamKeySubscription = "team keys are API keys; a subscription belongs to its owner"
	MsgAccountNotFound     = "account not found"
	MsgTeamKeyNotFound     = "team key not found"
)

// The agents an account is for, and the kinds of account.
const (
	AgentClaudeCode  = "claude-code"
	AgentCodex       = "codex"
	KindSubscription = "subscription"
	KindAPIKey       = "api_key"
)

const (
	maxNameRunes       = 64
	maxCredentialBytes = 16384
	// TimeLayout is RFC 3339 UTC with milliseconds.
	TimeLayout = "2006-01-02T15:04:05.000Z07:00"
)

// ValidAgent reports whether agent names an agent an account can be for.
func ValidAgent(agent string) bool { return agent == AgentClaudeCode || agent == AgentCodex }

// Account is a member's agent account or a team key, without its
// credential. OwnerID is the owning member's user id, empty for a team key.
type Account struct {
	ID        string `json:"id"`
	OwnerID   string `json:"-"`
	Team      bool   `json:"-"`
	Agent     string `json:"agent"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
}

// Handlers serves the account, team key and session preview endpoints.
type Handlers struct {
	DB     *apikit.DB
	Vault  *vault.Vault
	TeamID string
}

// Register adds the personal endpoints to the /me group, which admits
// members' own credentials carrying me:manage, and the team key endpoints
// to the team's group: writes behind the Admin check, the list open to
// every member.
func (h *Handlers) Register(me, teamGroup *echo.Group) {
	db := h.DB.SqlDB
	me.POST("/accounts", h.connect)
	me.GET("/accounts", h.listOwn)
	me.DELETE("/accounts/:id", h.removeOwn)
	me.GET("/session-preview", h.preview)

	teamGroup.POST("/keys", team.AdminOnly(db, h.addTeamKey))
	teamGroup.GET("/keys", h.listTeamKeys)
	teamGroup.DELETE("/keys/:id", team.AdminOnly(db, h.removeTeamKey))
}

// newAccount is a validated request to store an account or a team key.
type newAccount struct {
	agent, kind, name, credential string
}

// parseAccount validates a body in order, answering the first field that
// fails. A team key takes kind api_key or no kind, and refuses a
// subscription.
func parseAccount(body []byte, teamKey bool) (newAccount, error) {
	var fields map[string]json.RawMessage
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(trimmed, &fields) != nil {
		return newAccount{}, errors.New(MsgBadBody)
	}
	var req newAccount
	agent, ok := stringField(fields, "agent")
	if !ok || !ValidAgent(agent) {
		return req, errors.New(MsgBadAgent)
	}
	req.agent = agent

	kind, ok := stringField(fields, "kind")
	switch {
	case teamKey && isAbsent(fields, "kind"):
		req.kind = KindAPIKey
	case teamKey && ok && kind == KindSubscription:
		return req, errors.New(MsgTeamKeySubscription)
	case teamKey && ok && kind == KindAPIKey:
		req.kind = KindAPIKey
	case !teamKey && ok && (kind == KindSubscription || kind == KindAPIKey):
		req.kind = kind
	default:
		return req, errors.New(MsgBadKind)
	}

	name, ok := stringField(fields, "name")
	if n := utf8.RuneCountInString(name); !ok || n < 1 || n > maxNameRunes {
		return req, errors.New(MsgBadName)
	}
	req.name = name

	credential, ok := stringField(fields, "credential")
	if !ok || len(credential) < 1 || len(credential) > maxCredentialBytes {
		return req, errors.New(MsgBadCredential)
	}
	req.credential = credential
	return req, nil
}

// stringField decodes a field that must be a JSON string.
func stringField(fields map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := fields[key]
	if !ok {
		return "", false
	}
	var s *string
	if err := json.Unmarshal(raw, &s); err != nil || s == nil {
		return "", false
	}
	return *s, true
}

// isAbsent reports whether a field is missing or null.
func isAbsent(fields map[string]json.RawMessage, key string) bool {
	raw, ok := fields[key]
	return !ok || string(bytes.TrimSpace(raw)) == "null"
}

// readAccount reads and validates the request's body, answering 400 on the
// first field that fails.
func readAccount(c echo.Context, teamKey bool) (newAccount, error) {
	body, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return newAccount{}, echo.NewHTTPError(http.StatusBadRequest, MsgBadBody)
	}
	req, err := parseAccount(body, teamKey)
	if err != nil {
		return newAccount{}, echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	return req, nil
}

// insert seals the credential and stores the account in one transaction;
// check, when not nil, runs first inside it. ownerID is empty for a team
// key, whose addition is audited in the same transaction; createdBy is nil
// when the admin token adds the row.
func (h *Handlers) insert(c echo.Context, req newAccount, ownerID string, createdBy any, check func(*sql.Tx) error) (Account, error) {
	sealed, err := h.Vault.Seal([]byte(req.credential))
	if err != nil {
		return Account{}, err
	}
	a := Account{
		ID:        uuid.NewString(),
		OwnerID:   ownerID,
		Team:      ownerID == "",
		Agent:     req.agent,
		Kind:      req.kind,
		Name:      req.name,
		CreatedAt: time.Now().UTC().Format(TimeLayout),
	}
	ctx := c.Request().Context()
	err = h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if check != nil {
			if err := check(tx); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO outpost_agent_accounts (id, owner_id, agent, kind, name, sealed, created_at, created_by)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			a.ID, a.OwnerID, a.Agent, a.Kind, a.Name, sealed, a.CreatedAt, createdBy,
		); err != nil {
			return err
		}
		if !a.Team {
			return nil
		}
		return audit.Record(ctx, tx, audit.Entry{
			Actor:       audit.ActorFrom(c),
			Action:      audit.ActionTeamKeyAdd,
			SubjectKind: audit.SubjectTeamKey,
			SubjectID:   a.ID,
			Details:     map[string]any{"agent": a.Agent, "name": a.Name},
		})
	})
	return a, err
}

// remove deletes the row with the id and owner in one transaction, after
// check when it is not nil; no such row answers 404 with notFound. The
// removal of a team key (ownerID empty) is audited in the same
// transaction.
func (h *Handlers) remove(c echo.Context, id, ownerID, notFound string, check func(*sql.Tx) error) error {
	ctx := c.Request().Context()
	return h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if check != nil {
			if err := check(tx); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx,
			`DELETE FROM outpost_agent_accounts WHERE id = ? AND owner_id = ?`, id, ownerID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return echo.NewHTTPError(http.StatusNotFound, notFound)
		}
		if ownerID != "" {
			return nil
		}
		return audit.Record(ctx, tx, audit.Entry{
			Actor:       audit.ActorFrom(c),
			Action:      audit.ActionTeamKeyRemove,
			SubjectKind: audit.SubjectTeamKey,
			SubjectID:   id,
		})
	})
}

// list answers the rows of the owner, in the order they were stored.
func (h *Handlers) list(c echo.Context, ownerID string) ([]Account, error) {
	rows, err := h.DB.SqlDB.QueryContext(c.Request().Context(),
		`SELECT id, owner_id, agent, kind, name, created_at FROM outpost_agent_accounts
		  WHERE owner_id = ? ORDER BY rowid`, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Account{}
	for rows.Next() {
		var a Account
		if err := rows.Scan(&a.ID, &a.OwnerID, &a.Agent, &a.Kind, &a.Name, &a.CreatedAt); err != nil {
			return nil, err
		}
		a.Team = a.OwnerID == ""
		out = append(out, a)
	}
	return out, rows.Err()
}

// callerID is the user id of the person calling a personal endpoint, which
// team.RequirePerson guarantees is a person. It refuses a caller without
// one rather than let an empty owner name the team's keys.
func callerID(c echo.Context) (string, error) {
	if info := apikit.GetAuthInfo(c); info != nil && info.UserID != "" {
		return info.UserID, nil
	}
	return "", echo.NewHTTPError(http.StatusForbidden, team.MsgAdminTokenNotPerson)
}

// answer returns a refusal decided inside a transaction as the answer, and
// any other error as it is.
func answer(err error) error {
	var he *echo.HTTPError
	if errors.As(err, &he) {
		return he
	}
	return err
}

func (h *Handlers) connect(c echo.Context) error {
	req, err := readAccount(c, false)
	if err != nil {
		return err
	}
	me, err := callerID(c)
	if err != nil {
		return err
	}
	a, err := h.insert(c, req, me, me, nil)
	if err != nil {
		return answer(err)
	}
	return c.JSON(http.StatusCreated, a)
}

func (h *Handlers) listOwn(c echo.Context) error {
	me, err := callerID(c)
	if err != nil {
		return err
	}
	list, err := h.list(c, me)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string][]Account{"accounts": list})
}

func (h *Handlers) removeOwn(c echo.Context) error {
	me, err := callerID(c)
	if err != nil {
		return err
	}
	if err := h.remove(c, c.Param("id"), me, MsgAccountNotFound, nil); err != nil {
		return answer(err)
	}
	return c.NoContent(http.StatusNoContent)
}

func (h *Handlers) addTeamKey(c echo.Context) error {
	req, err := readAccount(c, true)
	if err != nil {
		return err
	}
	var createdBy any
	if info := apikit.GetAuthInfo(c); info != nil && info.CredentialType != "admin_token" {
		createdBy = info.UserID
	}
	a, err := h.insert(c, req, "", createdBy, func(tx *sql.Tx) error {
		return team.StillAdmin(c, tx, h.TeamID)
	})
	if err != nil {
		return answer(err)
	}
	return c.JSON(http.StatusCreated, a)
}

func (h *Handlers) listTeamKeys(c echo.Context) error {
	if err := apikit.RequirePermission(c, "team", "read"); err != nil {
		return err
	}
	list, err := h.list(c, "")
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string][]Account{"keys": list})
}

func (h *Handlers) removeTeamKey(c echo.Context) error {
	err := h.remove(c, c.Param("id"), "", MsgTeamKeyNotFound, func(tx *sql.Tx) error {
		return team.StillAdmin(c, tx, h.TeamID)
	})
	if err != nil {
		return answer(err)
	}
	return c.NoContent(http.StatusNoContent)
}

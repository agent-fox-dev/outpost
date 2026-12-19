package team

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/audit"
)

// The refusals of the invite endpoints.
const (
	MsgAdminTokenCannotJoin = "the admin token cannot join the team"
	MsgInviteNotFound       = "invite not found"
	MsgInviteRevoked        = "invite revoked"
	MsgInviteUsed           = "invite already used"
	MsgInviteExpired        = "invite expired"
	MsgAlreadyMember        = "already a member of the team"
	MsgInviteNotPending     = "invite is not pending"
)

const (
	defaultExpiresDays = 7
	maxExpiresDays     = 30
	timeLayout         = "2006-01-02T15:04:05Z"
)

// Invites serves the team's invite endpoints.
type Invites struct {
	DB          *apikit.DB
	TeamID      string
	ExternalURL string
}

// Register adds the Admin endpoints to the team's group and the accept
// endpoint to the API group, outside the membership check.
func (iv *Invites) Register(teamGroup, api *echo.Group) {
	db := iv.DB.SqlDB
	teamGroup.POST("/invites", adminOnly(db, iv.create))
	teamGroup.GET("/invites", adminOnly(db, iv.list))
	teamGroup.DELETE("/invites/:id", adminOnly(db, iv.revoke))
	api.POST("/invites/:token/accept", iv.accept)
}

// CreatedInvite is the answer to POST /team/invites: the only time the
// token and its link are shown.
type CreatedInvite struct {
	ID        string `json:"id"`
	Role      string `json:"role"`
	ExpiresAt string `json:"expires_at"`
	Token     string `json:"token"`
	URL       string `json:"url"`
}

// PendingInvite is one entry of GET /team/invites.
type PendingInvite struct {
	ID        string `json:"id"`
	Role      string `json:"role"`
	ExpiresAt string `json:"expires_at"`
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// parseInviteRequest validates the body of POST /team/invites and returns
// the role and the number of days until the invite expires.
func parseInviteRequest(body []byte) (string, int, error) {
	var req struct {
		Role        *string         `json:"role"`
		ExpiresDays json.RawMessage `json:"expires_days"`
	}
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return "", 0, errors.New("invalid request body: role must be member or admin and expires_days a whole number from 1 to 30")
		}
	}
	role := "member"
	if req.Role != nil {
		role = *req.Role
		if role != "member" && role != "admin" {
			return "", 0, errors.New("role must be member or admin")
		}
	}
	days := defaultExpiresDays
	if raw := strings.TrimSpace(string(req.ExpiresDays)); raw != "" && raw != "null" {
		var f float64
		if err := json.Unmarshal(req.ExpiresDays, &f); err != nil || f != math.Trunc(f) || f < 1 || f > maxExpiresDays {
			return "", 0, errors.New("expires_days must be a whole number from 1 to 30")
		}
		days = int(f)
	}
	return role, days, nil
}

func (iv *Invites) create(c echo.Context) error {
	body, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return apikit.WriteAPIError(c, http.StatusBadRequest, "invalid request body")
	}
	role, days, err := parseInviteRequest(body)
	if err != nil {
		return apikit.WriteAPIError(c, http.StatusBadRequest, err.Error())
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	token := hex.EncodeToString(raw)
	inv := CreatedInvite{
		ID:        uuid.NewString(),
		Role:      role,
		ExpiresAt: time.Now().UTC().Add(time.Duration(days) * 24 * time.Hour).Format(timeLayout),
		Token:     token,
		URL:       strings.TrimRight(iv.ExternalURL, "/") + "/join/" + token,
	}
	var createdBy any
	if info := apikit.GetAuthInfo(c); info != nil && info.CredentialType != "admin_token" {
		createdBy = info.UserID
	}
	ctx := c.Request().Context()
	err = iv.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if err := stillAdmin(c, tx, iv.TeamID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO outpost_invites (id, role, token_hash, expires_at, created_by) VALUES (?, ?, ?, ?, ?)`,
			inv.ID, inv.Role, hashToken(token), inv.ExpiresAt, createdBy,
		); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{
			Actor:       audit.ActorFrom(c),
			Action:      audit.ActionInviteCreate,
			SubjectKind: audit.SubjectInvite,
			SubjectID:   inv.ID,
			Details:     map[string]any{"role": inv.Role, "expires_at": inv.ExpiresAt},
		})
	})
	if err != nil {
		return answerRefusal(c, err)
	}
	return c.JSON(http.StatusCreated, inv)
}

func (iv *Invites) list(c echo.Context) error {
	rows, err := iv.DB.SqlDB.QueryContext(c.Request().Context(),
		`SELECT id, role, expires_at FROM outpost_invites
		  WHERE used_at IS NULL AND revoked_at IS NULL AND expires_at > ?
		  ORDER BY rowid`,
		apikit.NowUTC(),
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	list := []PendingInvite{}
	for rows.Next() {
		var p PendingInvite
		if err := rows.Scan(&p.ID, &p.Role, &p.ExpiresAt); err != nil {
			return err
		}
		list = append(list, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, list)
}

// inviteRow is a stored invite.
type inviteRow struct {
	id        string
	role      string
	expiresAt string
	revokedAt sql.NullString
	usedAt    sql.NullString
}

func (r inviteRow) expired(now string) bool { return r.expiresAt <= now }

func (r inviteRow) pending(now string) bool {
	return !r.revokedAt.Valid && !r.usedAt.Valid && !r.expired(now)
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func loadInvite(ctx context.Context, q rowQuerier, where string, arg any) (*inviteRow, error) {
	var r inviteRow
	err := q.QueryRowContext(ctx,
		`SELECT id, role, expires_at, revoked_at, used_at FROM outpost_invites WHERE `+where+` = ?`, arg,
	).Scan(&r.id, &r.role, &r.expiresAt, &r.revokedAt, &r.usedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &r, err
}

// refusal is an answer decided inside a transaction, which rolls it back.
type refusal struct {
	code    int
	message string
}

func (r *refusal) Error() string { return r.message }

func answerRefusal(c echo.Context, err error) error {
	var ref *refusal
	if errors.As(err, &ref) {
		return apikit.WriteAPIError(c, ref.code, ref.message)
	}
	return err
}

func (iv *Invites) revoke(c echo.Context) error {
	ctx := c.Request().Context()
	err := iv.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if err := stillAdmin(c, tx, iv.TeamID); err != nil {
			return err
		}
		inv, err := loadInvite(ctx, tx, "id", c.Param("id"))
		if err != nil {
			return err
		}
		if inv == nil {
			return &refusal{http.StatusNotFound, MsgInviteNotFound}
		}
		now := apikit.NowUTC()
		if !inv.pending(now) {
			return &refusal{http.StatusConflict, MsgInviteNotPending}
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE outpost_invites SET revoked_at = ? WHERE id = ? AND used_at IS NULL AND revoked_at IS NULL`,
			now, inv.id,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return &refusal{http.StatusConflict, MsgInviteNotPending}
		}
		return audit.Record(ctx, tx, audit.Entry{
			Actor:       audit.ActorFrom(c),
			Action:      audit.ActionInviteRevoke,
			SubjectKind: audit.SubjectInvite,
			SubjectID:   inv.id,
			Details:     map[string]any{"role": inv.role},
		})
	})
	if err != nil {
		return answerRefusal(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

// AcceptedInvite is the answer to POST /invites/{token}/accept.
type AcceptedInvite struct {
	Team TeamRef `json:"team"`
	Role string  `json:"role"`
}

// TeamRef names the team.
type TeamRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (iv *Invites) accept(c echo.Context) error {
	info := apikit.GetAuthInfo(c)
	if info == nil {
		return apikit.WriteAPIError(c, http.StatusUnauthorized, "unauthorized")
	}
	if info.CredentialType == "admin_token" {
		return apikit.WriteAPIError(c, http.StatusForbidden, MsgAdminTokenCannotJoin)
	}
	ctx := c.Request().Context()
	var answer AcceptedInvite
	err := iv.DB.WithTx(ctx, func(tx *sql.Tx) error {
		inv, err := loadInvite(ctx, tx, "token_hash", hashToken(c.Param("token")))
		if err != nil {
			return err
		}
		now := apikit.NowUTC()
		switch {
		case inv == nil:
			return &refusal{http.StatusNotFound, MsgInviteNotFound}
		case inv.revokedAt.Valid:
			return &refusal{http.StatusGone, MsgInviteRevoked}
		case inv.usedAt.Valid:
			return &refusal{http.StatusGone, MsgInviteUsed}
		case inv.expired(now):
			return &refusal{http.StatusGone, MsgInviteExpired}
		}
		member, err := IsMember(ctx, tx, iv.TeamID, info.UserID)
		if err != nil {
			return err
		}
		if member {
			return &refusal{http.StatusConflict, MsgAlreadyMember}
		}

		// Every check has passed; the conditional update admits one
		// acceptance of the invite, whatever runs concurrently.
		res, err := tx.ExecContext(ctx,
			`UPDATE outpost_invites SET used_at = ?, used_by = ?
			  WHERE id = ? AND used_at IS NULL AND revoked_at IS NULL`,
			now, info.UserID, inv.id,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return &refusal{http.StatusGone, MsgInviteUsed}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO org_members (org_id, user_id, created_at) VALUES (?, ?, ?)`,
			iv.TeamID, info.UserID, now,
		); err != nil {
			return err
		}
		apikitRole := "user"
		if inv.role == "admin" {
			apikitRole = "admin"
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE users SET role = ?, updated_at = ? WHERE id = ?`, apikitRole, now, info.UserID,
		); err != nil {
			return err
		}
		if err := audit.Record(ctx, tx, audit.Entry{
			Actor:       audit.ActorFrom(c),
			Action:      audit.ActionInviteAccept,
			SubjectKind: audit.SubjectInvite,
			SubjectID:   inv.id,
			Details:     map[string]any{"role": inv.role},
		}); err != nil {
			return err
		}
		answer.Role = inv.role
		answer.Team.ID = iv.TeamID
		return tx.QueryRowContext(ctx, `SELECT name FROM orgs WHERE id = ?`, iv.TeamID).Scan(&answer.Team.Name)
	})
	if err != nil {
		return answerRefusal(c, err)
	}
	return c.JSON(http.StatusOK, answer)
}

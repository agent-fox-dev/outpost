package team

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/audit"
)

// MsgNotMember is the refusal of a team endpoint to a signed-in user who is
// not a member of the team.
const MsgNotMember = "not a member of the team"

// Member is one member of the team as the API shows it.
type Member struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Email    string `json:"email"`
	Role     string `json:"role"`
}

// Team is the body of GET /team.
type Team struct {
	Name    string   `json:"name"`
	Members []Member `json:"members"`
}

// TeamRole maps an apikit role to the team role: apikit's admin is the
// team's Admin, every other role a Member.
func TeamRole(apikitRole string) string {
	if apikitRole == "admin" {
		return "admin"
	}
	return "member"
}

// IsMember reports whether the user belongs to the team's organization.
func IsMember(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, teamID, userID string) (bool, error) {
	var member bool
	err := q.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM org_members WHERE org_id = ? AND user_id = ?)`,
		teamID, userID,
	).Scan(&member)
	return member, err
}

// RequireMember is middleware for the team's endpoints. It runs after
// apikit's credential check: the admin token passes, a user in the team's
// organization passes, and any other signed-in user is refused with 403,
// whatever their apikit role or their token's scopes.
func RequireMember(db *sql.DB, teamID string) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			info := apikit.GetAuthInfo(c)
			if info == nil {
				return apikit.WriteAPIError(c, http.StatusUnauthorized, "unauthorized")
			}
			if info.CredentialType == "admin_token" {
				return next(c)
			}
			member, err := IsMember(c.Request().Context(), db, teamID, info.UserID)
			if err != nil {
				return err
			}
			if !member {
				return apikit.WriteAPIError(c, http.StatusForbidden, MsgNotMember)
			}
			return next(c)
		}
	}
}

// ListMembers returns the team's name and its members, in the order they
// joined.
func ListMembers(ctx context.Context, db *sql.DB, teamID string) (*Team, error) {
	t := &Team{Members: []Member{}}
	if err := db.QueryRowContext(ctx, `SELECT name FROM orgs WHERE id = ?`, teamID).Scan(&t.Name); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		`SELECT u.id, u.username, u.email, u.role
		   FROM org_members m JOIN users u ON u.id = m.user_id
		  WHERE m.org_id = ?
		  ORDER BY m.rowid`,
		teamID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.ID, &m.Username, &m.Email, &m.Role); err != nil {
			return nil, err
		}
		m.Role = TeamRole(m.Role)
		t.Members = append(t.Members, m)
	}
	return t, rows.Err()
}

// GetTeam serves GET /team: any member, or a PAT of a member carrying
// team:read.
func GetTeam(db *sql.DB, teamID string) echo.HandlerFunc {
	return func(c echo.Context) error {
		if err := apikit.RequirePermission(c, "team", "read"); err != nil {
			return err
		}
		t, err := ListMembers(c.Request().Context(), db, teamID)
		if err != nil {
			return err
		}
		return c.JSON(http.StatusOK, t)
	}
}

type signInKey struct{}

// MarkSignIn marks a request's context as a sign-in through an OAuth
// provider.
func MarkSignIn(ctx context.Context) context.Context {
	return context.WithValue(ctx, signInKey{}, true)
}

func isSignIn(ctx context.Context) bool {
	marked, _ := ctx.Value(signInKey{}).(bool)
	return marked
}

// JoinBootstrapAdmin is the hook apikit runs, inside the user's creation
// transaction, after it creates a user. On a sign-in, the first user whose
// email equals the bootstrap admin email (case-insensitively, as apikit
// compares it) joins the team as an Admin, whatever role apikit gave them;
// the claim is recorded so that it happens once. A user apikit creates
// otherwise (the admin token's POST /users) is left alone.
func JoinBootstrapAdmin(teamID string) apikit.AfterUserCreateFunc {
	return func(ctx context.Context, tx *sql.Tx, userID, _, email string) error {
		if !isSignIn(ctx) {
			return nil
		}
		var adminEmail string
		err := tx.QueryRowContext(ctx, `SELECT value FROM admin_config WHERE key = 'admin_email'`).Scan(&adminEmail)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !strings.EqualFold(strings.TrimSpace(adminEmail), strings.TrimSpace(email)) {
			return nil
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE outpost_team SET bootstrap_admin_id = ? WHERE id = 1 AND bootstrap_admin_id IS NULL`, userID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil
		}
		now := apikit.NowUTC()
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO org_members (org_id, user_id, created_at) VALUES (?, ?, ?)`,
			teamID, userID, now,
		); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE users SET role = 'admin', updated_at = ? WHERE id = ?`, now, userID)
		return err
	}
}

// The refusals of the member endpoints.
const (
	MsgLastAdmin      = "cannot remove the last admin"
	MsgMemberNotFound = "member not found"
	MsgBadRole        = "role must be admin or member"
)

// Members serves the team's member endpoints.
type Members struct {
	DB     *apikit.DB
	TeamID string
}

// Register adds the member endpoints to the team's group, behind the Admin
// check.
func (ms *Members) Register(teamGroup *echo.Group) {
	db := ms.DB.SqlDB
	teamGroup.PATCH("/members/:id", adminOnly(db, ms.setRole))
	teamGroup.DELETE("/members/:id", adminOnly(db, ms.remove))
}

// teamAdmins counts the users in the team's organization whose apikit role is
// admin, never apikit admins outside the team.
const teamAdmins = `(SELECT COUNT(*) FROM org_members m JOIN users u ON u.id = m.user_id
                      WHERE m.org_id = ? AND u.role = 'admin')`

func (ms *Members) setRole(c echo.Context) error {
	var req struct {
		Role *string `json:"role"`
	}
	if err := json.NewDecoder(c.Request().Body).Decode(&req); err != nil || req.Role == nil ||
		(*req.Role != "admin" && *req.Role != "member") {
		return apikit.WriteAPIError(c, http.StatusBadRequest, MsgBadRole)
	}
	ctx := c.Request().Context()
	id := c.Param("id")
	var answer Member
	err := ms.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if err := stillAdmin(c, tx, ms.TeamID); err != nil {
			return err
		}
		member, err := IsMember(ctx, tx, ms.TeamID, id)
		if err != nil {
			return err
		}
		if !member {
			return &refusal{http.StatusNotFound, MsgMemberNotFound}
		}
		now := apikit.NowUTC()
		// changed is whether the role changed; a role set to what it was
		// changes nothing and is not recorded.
		var changed bool
		if *req.Role == "admin" {
			res, err := tx.ExecContext(ctx, `UPDATE users SET role = 'admin', updated_at = ? WHERE id = ? AND role <> 'admin'`, now, id)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			changed = n == 1
		} else {
			// The guard is the first write: it demotes an Admin only while
			// another Admin remains in the team.
			res, err := tx.ExecContext(ctx,
				`UPDATE users SET role = 'user', updated_at = ?
				  WHERE id = ? AND role = 'admin' AND `+teamAdmins+` > 1`,
				now, id, ms.TeamID,
			)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				var role string
				if err := tx.QueryRowContext(ctx, `SELECT role FROM users WHERE id = ?`, id).Scan(&role); err != nil {
					return err
				}
				if role == "admin" {
					return &refusal{http.StatusConflict, MsgLastAdmin}
				}
			} else {
				changed = n == 1
			}
		}
		if changed {
			from := "member"
			if *req.Role == "member" {
				from = "admin"
			}
			if err := audit.Record(ctx, tx, audit.Entry{
				Actor:       audit.ActorFrom(c),
				Action:      audit.ActionMemberRole,
				SubjectKind: audit.SubjectMember,
				SubjectID:   id,
				Details:     map[string]any{"from": from, "to": *req.Role},
			}); err != nil {
				return err
			}
		}
		if err := tx.QueryRowContext(ctx, `SELECT id, username, email, role FROM users WHERE id = ?`, id).
			Scan(&answer.ID, &answer.Username, &answer.Email, &answer.Role); err != nil {
			return err
		}
		answer.Role = TeamRole(answer.Role)
		return nil
	})
	if err != nil {
		return answerRefusal(c, err)
	}
	return c.JSON(http.StatusOK, answer)
}

func (ms *Members) remove(c echo.Context) error {
	ctx := c.Request().Context()
	id := c.Param("id")
	err := ms.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if err := stillAdmin(c, tx, ms.TeamID); err != nil {
			return err
		}
		member, err := IsMember(ctx, tx, ms.TeamID, id)
		if err != nil {
			return err
		}
		if !member {
			return &refusal{http.StatusNotFound, MsgMemberNotFound}
		}
		// The guard is the first write: it removes an Admin only while
		// another Admin remains in the team.
		res, err := tx.ExecContext(ctx,
			`DELETE FROM org_members
			  WHERE org_id = ? AND user_id = ?
			    AND ((SELECT role FROM users WHERE id = ?) <> 'admin' OR `+teamAdmins+` > 1)`,
			ms.TeamID, id, id, ms.TeamID,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return &refusal{http.StatusConflict, MsgLastAdmin}
		}
		now := apikit.NowUTC()
		for _, stmt := range []string{
			`UPDATE users SET role = 'user', updated_at = ? WHERE id = ?`,
			`UPDATE api_keys SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`,
			`UPDATE pats SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`,
		} {
			if _, err := tx.ExecContext(ctx, stmt, now, id); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, audit.Entry{
			Actor:       audit.ActorFrom(c),
			Action:      audit.ActionMemberRemove,
			SubjectKind: audit.SubjectMember,
			SubjectID:   id,
		})
	})
	if err != nil {
		return answerRefusal(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

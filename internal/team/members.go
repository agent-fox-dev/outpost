package team

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"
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

// JoinBootstrapAdmin is the hook apikit runs, inside the user's creation
// transaction, after it creates a user: the first user whose email equals
// the bootstrap admin email (case-insensitively, as apikit compares it)
// joins the team as an Admin, whatever role apikit gave them.
func JoinBootstrapAdmin(teamID string) apikit.AfterUserCreateFunc {
	return func(ctx context.Context, tx *sql.Tx, userID, _, email string) error {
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
		var earlier int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM users WHERE id <> ? AND lower(trim(email)) = lower(trim(?))`,
			userID, email,
		).Scan(&earlier); err != nil {
			return err
		}
		if earlier > 0 {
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

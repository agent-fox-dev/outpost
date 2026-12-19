package team

import (
	"database/sql"
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"
)

// MsgForbidden is the refusal of an Admin endpoint to a member who is not an
// Admin.
const MsgForbidden = "forbidden"

// RequireAdmin is the Admin check of the team's Admin endpoints, run after
// the membership check. A PAT without team:admin is refused first with
// apikit's "insufficient permissions", whoever its user is. Then the admin
// token, the API key of a user whose apikit role is admin, and a PAT
// carrying team:admin whose user is an admin pass; anything else gets 403
// "forbidden".
func RequireAdmin(c echo.Context, db *sql.DB) error {
	if err := apikit.RequirePermission(c, "team", "admin"); err != nil {
		return err
	}
	return RequireAdminRole(c, db)
}

// RequireAdminRole is the Admin check of endpoints guarded by a scope of
// their own rather than team:admin, run after the membership check and the
// scope check: it asks for no scope. The admin token and any credential of
// a user whose apikit role is admin pass; anything else gets 403
// "forbidden".
func RequireAdminRole(c echo.Context, db *sql.DB) error {
	info := apikit.GetAuthInfo(c)
	if info == nil {
		return apikit.WriteAPIError(c, http.StatusUnauthorized, "unauthorized")
	}
	if info.CredentialType == "admin_token" {
		return nil
	}
	var role string
	err := db.QueryRowContext(c.Request().Context(), `SELECT role FROM users WHERE id = ?`, info.UserID).Scan(&role)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if role != "admin" {
		return echo.NewHTTPError(http.StatusForbidden, MsgForbidden)
	}
	return nil
}

// adminOnly wraps a handler with RequireAdmin.
func adminOnly(db *sql.DB, h echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if err := RequireAdmin(c, db); err != nil {
			return err
		}
		return h(c)
	}
}

// stillAdmin repeats the Admin check inside a write's transaction: the caller
// must still be an Admin of the team when the write happens, not only when
// the request arrived, so a request racing the caller's own demotion or
// removal writes nothing.
func stillAdmin(c echo.Context, tx *sql.Tx, teamID string) error {
	info := apikit.GetAuthInfo(c)
	if info == nil {
		return &refusal{http.StatusUnauthorized, "unauthorized"}
	}
	if info.CredentialType == "admin_token" {
		return nil
	}
	var admin bool
	if err := tx.QueryRowContext(c.Request().Context(),
		`SELECT EXISTS(SELECT 1 FROM org_members m JOIN users u ON u.id = m.user_id
		                WHERE m.org_id = ? AND m.user_id = ? AND u.role = 'admin')`,
		teamID, info.UserID,
	).Scan(&admin); err != nil {
		return err
	}
	if !admin {
		return &refusal{http.StatusForbidden, MsgForbidden}
	}
	return nil
}

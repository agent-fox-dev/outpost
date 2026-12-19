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

package team

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"
)

// MsgAdminTokenNotPerson is the refusal of a personal endpoint to the
// bootstrap admin token, which belongs to no person.
const MsgAdminTokenNotPerson = "the admin token has no personal accounts or secrets"

// RequirePerson is middleware for the personal endpoints, run after the
// membership check: the bootstrap admin token is refused with 403, any
// person's credential passes.
func RequirePerson(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		info := apikit.GetAuthInfo(c)
		if info == nil {
			return apikit.WriteAPIError(c, http.StatusUnauthorized, "unauthorized")
		}
		if info.CredentialType == "admin_token" {
			return apikit.WriteAPIError(c, http.StatusForbidden, MsgAdminTokenNotPerson)
		}
		return next(c)
	}
}

// AdminOnly wraps a handler with RequireAdmin, for the Admin endpoints of
// other packages.
func AdminOnly(db *sql.DB, h echo.HandlerFunc) echo.HandlerFunc { return adminOnly(db, h) }

// StillAdmin repeats the Admin check inside a write's transaction, for the
// Admin writes of other packages. A caller who is no longer an Admin gets an
// *echo.HTTPError, which the write returns to roll the transaction back and
// then answers.
func StillAdmin(c echo.Context, tx *sql.Tx, teamID string) error {
	err := stillAdmin(c, tx, teamID)
	var ref *refusal
	if errors.As(err, &ref) {
		return echo.NewHTTPError(ref.code, ref.message)
	}
	return err
}

// CallerID is the user id of the person calling a personal endpoint, which
// RequirePerson guarantees is a person. It refuses a caller without one
// with 403 MsgAdminTokenNotPerson rather than let an empty owner name the
// team's own keys or secrets.
func CallerID(c echo.Context) (string, error) {
	if info := apikit.GetAuthInfo(c); info != nil && info.UserID != "" {
		return info.UserID, nil
	}
	return "", echo.NewHTTPError(http.StatusForbidden, MsgAdminTokenNotPerson)
}

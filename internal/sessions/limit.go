package sessions

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"
)

// apiPrefix is where the API is mounted.
const apiPrefix = "/api/v1"

// MsgLimited is the refusal of a session token outside its task's routes.
const MsgLimited = "this token is limited to task %d"

// Limit is root middleware, run after Echo chose the route and before
// apikit's own checks, so that apikit's routes are covered too: a request
// whose credential is a session token may reach only its task's routes,
// GET /workspaces and /workspaces/:ref, GET /events?task=<its task> and
// /mcp; anything else is answered 403 MsgLimited. The credential decides,
// as apikit validates it, never the header's form. The request is marked
// as a session token's for TaskOf.
func Limit(db *apikit.DB) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			header := c.Request().Header.Get("Authorization")
			if header == "" {
				return next(c)
			}
			ctx := c.Request().Context()
			info, err := apikit.ValidateCredential(ctx, db, strings.TrimPrefix(header, "Bearer "))
			if err != nil || info == nil || info.CredentialType != "pat" || info.TokenID == "" {
				return next(c)
			}
			var n int64
			err = db.SqlDB.QueryRowContext(ctx, `SELECT task_number FROM outpost_session_tokens WHERE token_id = ?`, info.TokenID).Scan(&n)
			if errors.Is(err, sql.ErrNoRows) {
				return next(c)
			}
			if err != nil {
				return err
			}
			c.Set(sessionTaskKey, n)
			if allowed(c, n) {
				return next(c)
			}
			return apikit.WriteAPIError(c, http.StatusForbidden, fmt.Sprintf(MsgLimited, n))
		}
	}
}

// sessionTaskKey is the key of the echo context's value Limit sets for a
// request whose credential is a session token: its task's number.
const sessionTaskKey = "outpost.session.task"

// TaskOf reports whether the request's credential is a session token, and
// the number of its task. It answers what Limit, which runs for every
// request, found.
func TaskOf(c echo.Context) (int64, bool) {
	n, ok := c.Get(sessionTaskKey).(int64)
	return n, ok
}

// allowed reports whether a session token of task n may take the route
// Echo chose.
func allowed(c echo.Context, n int64) bool {
	path, method := c.Path(), c.Request().Method
	task := strconv.FormatInt(n, 10)
	switch {
	case path == apiPrefix+"/tasks/:n" || strings.HasPrefix(path, apiPrefix+"/tasks/:n/"):
		return c.Param("n") == task
	case path == apiPrefix+"/workspaces" || path == apiPrefix+"/workspaces/:ref":
		return method == http.MethodGet
	case path == apiPrefix+"/events":
		return method == http.MethodGet && c.QueryParam("task") == task
	case path == apiPrefix+"/mcp":
		return true
	}
	return false
}

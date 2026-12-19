package server

import (
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"
)

// MsgAdminTokenOnly refuses an apikit admin route to every credential but
// the bootstrap admin token.
const MsgAdminTokenOnly = "only the admin token may call this endpoint"

// apikitAdminRoutes are apikit's routes that call its RequireAdmin, below the
// mount point; ":" marks a path parameter. GET /orgs/{id} and GET
// /orgs/{id}/members are open to the organization's members and are not
// listed.
var apikitAdminRoutes = []struct{ method, pattern string }{
	{http.MethodPost, "/users"},
	{http.MethodGet, "/users"},
	{http.MethodGet, "/users/:id"},
	{http.MethodPatch, "/users/:id"},
	{http.MethodDelete, "/users/:id"},
	{http.MethodPost, "/users/:id/promote"},
	{http.MethodPost, "/users/:id/demote"},
	{http.MethodPost, "/users/:id/block"},
	{http.MethodPost, "/users/:id/unblock"},
	{http.MethodGet, "/users/:id/keys"},
	{http.MethodDelete, "/users/:id/keys/:key_id"},
	{http.MethodGet, "/users/:id/tokens"},
	{http.MethodPost, "/users/:id/tokens"},
	{http.MethodDelete, "/users/:id/tokens/:token_id"},
	{http.MethodPost, "/orgs"},
	{http.MethodGet, "/orgs"},
	{http.MethodPatch, "/orgs/:id"},
	{http.MethodDelete, "/orgs/:id"},
	{http.MethodPost, "/orgs/:id/block"},
	{http.MethodPost, "/orgs/:id/unblock"},
	{http.MethodPut, "/orgs/:id/members/:user_id"},
	{http.MethodDelete, "/orgs/:id/members/:user_id"},
}

// matchPattern reports whether a path below the mount point matches a route
// pattern segment by segment.
func matchPattern(pattern, path string) bool {
	ps := strings.Split(strings.Trim(pattern, "/"), "/")
	xs := strings.Split(strings.Trim(path, "/"), "/")
	if len(ps) != len(xs) {
		return false
	}
	for i, p := range ps {
		if strings.HasPrefix(p, ":") {
			if xs[i] == "" {
				return false
			}
			continue
		}
		if p != xs[i] {
			return false
		}
	}
	return true
}

func isApikitAdminRoute(method, path string) bool {
	rest, ok := strings.CutPrefix(path, MountPoint)
	if !ok || (rest != "" && !strings.HasPrefix(rest, "/")) {
		return false
	}
	for _, r := range apikitAdminRoutes {
		if r.method == method && matchPattern(r.pattern, rest) {
			return true
		}
	}
	return false
}

// adminTokenOnly refuses apikit's admin routes, before apikit's handlers run,
// to every valid credential that is not the bootstrap admin token: apikit
// lets an admin user's API key through, and Outpost's Admins are apikit
// admins. A request with no credential or an invalid one passes on, for
// apikit to answer 401.
func adminTokenOnly(db *apikit.DB) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			req := c.Request()
			if !isApikitAdminRoute(req.Method, req.URL.Path) {
				return next(c)
			}
			token, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
			if !ok || token == "" {
				return next(c)
			}
			info, err := apikit.ValidateCredential(req.Context(), db, token)
			if err != nil || info == nil {
				return next(c)
			}
			if info.CredentialType != "admin_token" {
				return apikit.WriteAPIError(c, http.StatusForbidden, MsgAdminTokenOnly)
			}
			return next(c)
		}
	}
}

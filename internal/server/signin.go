package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/team"
)

// signIn runs on apikit's sign-in route, after apikit's own middleware and
// before its handler. It answers a sign-in that names a provider the
// configuration does not hold with 404 (apikit would answer 400), comparing
// the name with the providers config.toml names, not with the provider
// types apikit knows, and restores the request body for apikit. A sign-in
// it lets through is marked on the request's context, so that the
// bootstrap-admin hook acts on sign-ins only.
func signIn(callbackRoute string, configured []string, maxBody int64) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			req := c.Request()
			if req.Method != http.MethodPost || c.Path() != callbackRoute {
				return next(c)
			}
			c.SetRequest(req.WithContext(team.MarkSignIn(req.Context())))
			req = c.Request()
			if req.Body == nil {
				return next(c)
			}
			// Read at most one byte past the body limit: a larger body is
			// left for apikit's own limit to refuse.
			head, err := io.ReadAll(io.LimitReader(req.Body, maxBody+1))
			req.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(head), req.Body), req.Body}
			if err != nil || int64(len(head)) > maxBody {
				return next(c)
			}
			// Decode the first JSON value only, as apikit's binding does.
			var body struct {
				Provider string `json:"provider"`
			}
			if json.NewDecoder(bytes.NewReader(head)).Decode(&body) != nil || body.Provider == "" {
				return next(c)
			}
			if !slices.Contains(configured, body.Provider) {
				return apikit.WriteAPIError(c, http.StatusNotFound, "unknown provider: "+body.Provider)
			}
			return next(c)
		}
	}
}

// redactInviteToken keeps an invite's token out of the request log: once the
// accept route has answered, the request's path names the route instead of
// the token, before apikit's logging middleware, which runs around this
// one, writes it.
func redactInviteToken(acceptRoute string) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			err := next(c)
			if c.Path() == acceptRoute {
				c.Request().URL.Path = MountPoint + "/invites/{token}/accept"
				c.Request().URL.RawPath = ""
			}
			return err
		}
	}
}

// redactUIToken keeps an invite's token out of the request log when it
// comes as a link (/join/<token>) or the UI's invite page
// (/ui/invite/<token>): the path names the route instead, after the answer
// and before apikit's logging middleware writes it.
func redactUIToken(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		err := next(c)
		u := c.Request().URL
		for _, prefix := range []string{"/join/", "/ui/invite/"} {
			if strings.HasPrefix(u.Path, prefix) {
				u.Path, u.RawPath = prefix+"{token}", ""
			}
		}
		return err
	}
}

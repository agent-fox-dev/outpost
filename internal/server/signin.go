package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"
)

// unknownProvider answers a sign-in that names a provider the configuration
// does not hold with 404, before apikit's callback handler runs (which would
// answer 400). It compares the name with the providers config.toml names,
// not with the provider types apikit knows, and restores the request body
// for apikit.
func unknownProvider(callbackPath string, configured []string, maxBody int64) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			req := c.Request()
			if req.Method != http.MethodPost || req.URL.Path != callbackPath || req.Body == nil {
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
			var body struct {
				Provider string `json:"provider"`
			}
			if json.Unmarshal(head, &body) != nil || body.Provider == "" {
				return next(c)
			}
			if !slices.Contains(configured, body.Provider) {
				return apikit.WriteAPIError(c, http.StatusNotFound, "unknown provider: "+body.Provider)
			}
			return next(c)
		}
	}
}

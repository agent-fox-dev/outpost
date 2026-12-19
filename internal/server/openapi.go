package server

import (
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/agent-fox-dev/outpost/api"
)

// serveOpenAPI answers GET /openapi.yaml with the embedded OpenAPI document.
// It is registered on the API group before apikit's handlers, so it needs no
// credential.
func serveOpenAPI(c echo.Context) error {
	return c.Blob(http.StatusOK, "application/yaml", api.OpenAPI)
}

// Package api holds the OpenAPI document of Outpost's HTTP API.
package api

import _ "embed"

// OpenAPI is the server's OpenAPI 3.1 document, served at
// GET /api/v1/openapi.yaml.
//
//go:embed openapi.yaml
var OpenAPI []byte

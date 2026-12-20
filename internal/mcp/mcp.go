package mcp

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"strings"

	"github.com/labstack/echo/v4"
)

// ProtocolVersion is the MCP version the server speaks, whatever version
// the client asks for.
const ProtocolVersion = "2025-06-18"

// apiPrefix is where the REST operations are mounted.
const apiPrefix = "/api/v1"

// maxBody bounds a JSON-RPC request.
const maxBody = 1 << 20

// JSON-RPC error codes.
const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeNoMethod       = -32601
	codeInvalidParams  = -32602
)

// Handler serves MCP over a registry: initialize, ping, tools/list and
// tools/call, each a JSON-RPC 2.0 request answered in one JSON body.
type Handler struct {
	// Registry holds the tools; nil means Default.
	Registry *Registry
	// Router serves the REST request a tool call runs: the server's Echo
	// instance.
	Router http.Handler
}

func (h *Handler) registry() *Registry {
	if h.Registry != nil {
		return h.Registry
	}
	return Default
}

// Register mounts POST /mcp on the API group, behind apikit's credential
// check only: the request a tool runs applies every other check. GET and
// DELETE /mcp answer 405 with Allow: POST.
func (h *Handler) Register(api *echo.Group) {
	api.POST("/mcp", echo.WrapHandler(h))
	notAllowed := func(c echo.Context) error {
		c.Response().Header().Set("Allow", http.MethodPost)
		return echo.NewHTTPError(http.StatusMethodNotAllowed, "method not allowed")
	}
	api.GET("/mcp", notAllowed)
	api.DELETE("/mcp", notAllowed)
}

// request is a JSON-RPC 2.0 request; ID is nil for a notification.
type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ServeHTTP answers one JSON-RPC request.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil || !json.Valid(body) {
		writeError(w, nil, codeParse, "parse error")
		return
	}
	var req request
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, nil, codeInvalidRequest, "invalid request")
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		writeError(w, req.ID, codeInvalidRequest, "invalid request")
		return
	}
	if req.ID == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	switch req.Method {
	case "initialize":
		writeResult(w, req.ID, map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "outpost", "version": version()},
		})
	case "ping":
		writeResult(w, req.ID, map[string]any{})
	case "tools/list":
		tools := []map[string]any{}
		for _, t := range h.registry().Tools() {
			tools = append(tools, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": t.InputSchema})
		}
		writeResult(w, req.ID, map[string]any{"tools": tools})
	case "tools/call":
		h.call(w, r, req)
	default:
		writeError(w, req.ID, codeNoMethod, "method not found")
	}
}

// call runs a tool: the arguments checked against its schema, then its
// REST request through the router with the caller's Authorization header.
func (h *Handler) call(w http.ResponseWriter, r *http.Request, req request) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if len(req.Params) > 0 && json.Unmarshal(req.Params, &params) != nil {
		writeError(w, req.ID, codeInvalidParams, "params must be an object")
		return
	}
	e, ok := h.registry().lookup(params.Name)
	if !ok {
		writeError(w, req.ID, codeInvalidParams, "unknown tool "+params.Name)
		return
	}
	args := map[string]any{}
	if len(params.Arguments) > 0 && string(params.Arguments) != "null" {
		dec := json.NewDecoder(bytes.NewReader(params.Arguments))
		dec.UseNumber()
		if err := dec.Decode(&args); err != nil {
			writeError(w, req.ID, codeInvalidParams, "arguments must be an object")
			return
		}
	}
	if err := e.schema.check(args); err != nil {
		writeError(w, req.ID, codeInvalidParams, err.Error())
		return
	}

	path, query, body := e.tool.Build(args)
	target := apiPrefix + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			writeError(w, req.ID, codeInvalidParams, "arguments must be JSON")
			return
		}
		reader = bytes.NewReader(raw)
	}
	inner, err := http.NewRequestWithContext(r.Context(), e.tool.Method, target, reader)
	if err != nil {
		writeError(w, req.ID, codeInvalidParams, "invalid arguments")
		return
	}
	if reader != nil {
		inner.Header.Set("Content-Type", "application/json")
	}
	inner.Header.Set("Authorization", r.Header.Get("Authorization"))
	inner.RemoteAddr = r.RemoteAddr
	inner.Host = r.Host
	rec := httptest.NewRecorder()
	h.Router.ServeHTTP(rec, inner)

	out := bytes.TrimSpace(rec.Body.Bytes())
	if rec.Code/100 == 2 {
		if len(out) == 0 {
			out = []byte("{}")
		}
		writeResult(w, req.ID, map[string]any{
			"content":           []map[string]any{{"type": "text", "text": string(out)}},
			"structuredContent": json.RawMessage(out),
			"isError":           false,
		})
		return
	}
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	msg := http.StatusText(rec.Code)
	if json.Unmarshal(out, &env) == nil && env.Error.Message != "" {
		msg = env.Error.Message
	}
	writeResult(w, req.ID, map[string]any{
		"content": []map[string]any{{"type": "text", "text": msg}},
		"isError": true,
	})
}

func writeResult(w http.ResponseWriter, id json.RawMessage, result any) {
	write(w, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func writeError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	if id == nil {
		id = json.RawMessage("null")
	}
	write(w, map[string]any{"jsonrpc": "2.0", "id": id, "error": rpcError{Code: code, Message: msg}})
}

func write(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(v)
}

// version is the binary's module version, "dev" when it has none.
func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && !strings.HasPrefix(info.Main.Version, "(") {
		return info.Main.Version
	}
	return "dev"
}

package mcp_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/mcp"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// answer is one answer of POST /mcp.
type answer struct {
	Status int
	Header http.Header
	Body   []byte

	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// result is a tools/call result.
type result struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

// text is the result's one text content.
func (r result) text(t testing.TB) string {
	t.Helper()
	if len(r.Content) != 1 || r.Content[0].Type != "text" {
		t.Fatalf("content %+v, want one text item", r.Content)
	}
	return r.Content[0].Text
}

func decode(t testing.TB, status int, header http.Header, body []byte) answer {
	t.Helper()
	a := answer{Status: status, Header: header, Body: body}
	if len(body) > 0 && status == http.StatusOK {
		if err := json.Unmarshal(body, &a); err != nil {
			t.Fatalf("decoding the answer %s: %v", body, err)
		}
	}
	return a
}

// post sends the raw body to POST /api/v1/mcp with the credential.
func post(t testing.TB, s *servertest.Server, credential string, body []byte) answer {
	t.Helper()
	r := s.DoRaw(t, http.MethodPost, "/api/v1/mcp", credential, body)
	return decode(t, r.Status, r.Header, r.Body)
}

// rpc sends a JSON-RPC request of the method and params with id 7.
func rpc(t testing.TB, s *servertest.Server, credential, method string, params any) answer {
	t.Helper()
	req := map[string]any{"jsonrpc": "2.0", "id": 7, "method": method}
	if params != nil {
		req["params"] = params
	}
	b, _ := json.Marshal(req)
	return post(t, s, credential, b)
}

// serve sends the JSON-RPC request to a handler built over the registry.
func serve(t testing.TB, h *mcp.Handler, method string, params any) answer {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": method, "params": params})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(b)))
	return decode(t, rec.Code, rec.Header(), rec.Body.Bytes())
}

// tool calls the tool with the arguments and answers its result, failing
// the test on a JSON-RPC error.
func tool(t testing.TB, s *servertest.Server, credential, name string, args map[string]any) result {
	t.Helper()
	a := rpc(t, s, credential, "tools/call", map[string]any{"name": name, "arguments": args})
	if a.Status != http.StatusOK || a.Error != nil {
		t.Fatalf("tools/call %s: status %d: %s", name, a.Status, a.Body)
	}
	var r result
	if err := json.Unmarshal(a.Result, &r); err != nil {
		t.Fatalf("tools/call %s: result %s: %v", name, a.Result, err)
	}
	return r
}

// rpcError checks the answer is the JSON-RPC error with the request's id.
func rpcError(t testing.TB, what string, a answer, id string, code int, msg string) {
	t.Helper()
	if a.Status != http.StatusOK || a.Error == nil || a.Error.Code != code || a.Error.Message != msg || string(a.ID) != id {
		t.Fatalf("%s: status %d, %s; want error %d %q with id %s", what, a.Status, a.Body, code, msg, id)
	}
}

func TestMCP_Handshake(t *testing.T) {
	s := servertest.NewSessions(t)
	for _, v := range []string{"2025-06-18", "2024-11-05"} {
		a := rpc(t, s.Server, s.A.Key, "initialize", map[string]any{
			"protocolVersion": v, "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "1"},
		})
		var r struct {
			ProtocolVersion string `json:"protocolVersion"`
			Capabilities    struct {
				Tools *struct {
					ListChanged *bool `json:"listChanged"`
				} `json:"tools"`
			} `json:"capabilities"`
			ServerInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		}
		if err := json.Unmarshal(a.Result, &r); err != nil || a.JSONRPC != "2.0" || string(a.ID) != "7" {
			t.Fatalf("initialize %s: %s (%v)", v, a.Body, err)
		}
		if r.ProtocolVersion != "2025-06-18" || r.Capabilities.Tools == nil || r.Capabilities.Tools.ListChanged == nil ||
			*r.Capabilities.Tools.ListChanged || r.ServerInfo.Name != "outpost" || r.ServerInfo.Version == "" {
			t.Fatalf("initialize %s: result %s", v, a.Result)
		}
		if ct := a.Header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("initialize: Content-Type %q", ct)
		}
	}
	a := rpc(t, s.Server, s.A.Key, "ping", nil)
	if string(a.Result) != "{}" || string(a.ID) != "7" || a.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("ping: %s", a.Body)
	}
	n := post(t, s.Server, s.A.Key, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if n.Status != http.StatusAccepted || len(n.Body) != 0 {
		t.Fatalf("a notification: status %d, body %q; want 202 and none", n.Status, n.Body)
	}
	for _, m := range []string{http.MethodGet, http.MethodDelete} {
		r := s.Do(t, m, "/api/v1/mcp", s.A.Key, nil)
		if r.Status != http.StatusMethodNotAllowed || r.Header.Get("Allow") != http.MethodPost {
			t.Fatalf("%s /mcp: status %d, Allow %q; want 405 and POST", m, r.Status, r.Header.Get("Allow"))
		}
	}
}

// required is each tool's required arguments.
var required = map[string][]string{
	"archive_task":     {"number"},
	"cancel_checkin":   {"number", "id"},
	"create_item":      {"workspace", "kind"},
	"create_task":      {"workspace", "agent", "model", "prompt"},
	"get_item":         {"number"},
	"get_task":         {"number"},
	"get_workspace":    {"ref"},
	"list_checkins":    {"number"},
	"list_items":       {},
	"list_tasks":       {},
	"list_workspaces":  {},
	"read_transcript":  {"number"},
	"request_human":    {"number", "kind", "question"},
	"schedule_checkin": {"number", "note"},
	"send_message":     {"number", "text"},
	"spawn_task":       {"number", "brief"},
	"wait_for_ci":      {"number", "ref"},
	"withdraw_message": {"number", "id"},
}

// listed is a tools/list result.
type listed struct {
	Tools []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		InputSchema struct {
			Type       string `json:"type"`
			Required   []string
			Properties map[string]struct {
				Type  string `json:"type"`
				Items *struct {
					Type string `json:"type"`
				} `json:"items"`
			} `json:"properties"`
		} `json:"inputSchema"`
	} `json:"tools"`
}

func toolsList(t testing.TB, a answer) listed {
	t.Helper()
	var l listed
	if a.Status != http.StatusOK || json.Unmarshal(a.Result, &l) != nil {
		t.Fatalf("tools/list: status %d: %s", a.Status, a.Body)
	}
	return l
}

func TestMCP_ToolsList(t *testing.T) {
	s := servertest.NewSessions(t)
	l := toolsList(t, rpc(t, s.Server, s.A.Key, "tools/list", nil))
	var names []string
	for _, tl := range l.Tools {
		names = append(names, tl.Name)
		want, ok := required[tl.Name]
		if !ok {
			continue
		}
		got := slices.Clone(tl.InputSchema.Required)
		slices.Sort(got)
		want = slices.Sorted(slices.Values(want))
		if tl.Description == "" || tl.InputSchema.Type != "object" || !slices.Equal(got, want) {
			t.Fatalf("tool %s: description %q, schema type %q, required %v; want a description, object and %v",
				tl.Name, tl.Description, tl.InputSchema.Type, got, want)
		}
	}
	want := []string{"archive_task", "cancel_checkin", "create_item", "create_task", "get_item", "get_task", "get_workspace",
		"list_checkins", "list_items", "list_tasks", "list_workspaces", "read_transcript", "request_human", "schedule_checkin",
		"send_message", "spawn_task", "wait_for_ci", "withdraw_message"}
	if !slices.Equal(names, want) {
		t.Fatalf("tools %v, want %v", names, want)
	}

	reg := mcp.NewRegistry()
	for _, name := range []string{"zeta", "alpha"} {
		if err := reg.Register(mcp.Tool{Name: name, Description: name, Method: http.MethodGet, Path: "/" + name,
			InputSchema: mcp.Object(nil)}); err != nil {
			t.Fatal(err)
		}
	}
	l = toolsList(t, serve(t, &mcp.Handler{Registry: reg}, "tools/list", nil))
	if len(l.Tools) != 2 || l.Tools[0].Name != "alpha" || l.Tools[1].Name != "zeta" {
		t.Fatalf("a registry of zeta then alpha lists %+v, want alpha, zeta", l.Tools)
	}
}

func TestMCP_ToolsCall(t *testing.T) {
	s := servertest.NewSessions(t)
	n := s.CreateTask(t, s.A.Key, "say 1")
	s.WaitState(t, n, "idle")

	r := tool(t, s.Server, s.A.Key, "get_task", map[string]any{"number": n})
	view := s.Do(t, http.MethodGet, fmt.Sprintf("/api/v1/tasks/%d", n), s.A.Key, nil)
	if r.IsError || r.text(t) != string(bytes.TrimSpace(view.Body)) || !sameJSON(r.StructuredContent, view.Body) {
		t.Fatalf("get_task: %+v (structured %s), want the view %s", r, r.StructuredContent, view.Body)
	}

	if r := tool(t, s.Server, s.B.Key, "get_task", map[string]any{"number": n}); !r.IsError || r.text(t) != "task not found" {
		t.Fatalf("get_task of another's task: %+v", r)
	}

	count := func() int {
		var k int
		if err := s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_messages`).Scan(&k); err != nil {
			t.Fatal(err)
		}
		return k
	}
	before := count()
	readOnly := s.CreatePAT(t, s.A.Key, "tasks:read")
	if r := tool(t, s.Server, readOnly, "send_message", map[string]any{"number": n, "text": "hi"}); !r.IsError || r.text(t) != "insufficient permissions" {
		t.Fatalf("send_message without tasks:drive: %+v", r)
	}
	if count() != before {
		t.Fatal("a refused send_message stored a message")
	}

	busy := s.CreateTask(t, s.A.Key, "sleep 2")
	s.WaitState(t, busy, "working")
	id, state := s.SendMessage(t, s.A.Key, busy, "later", "")
	if state != "queued" {
		t.Fatalf("a message to a working task is %s, want queued", state)
	}
	r = tool(t, s.Server, s.A.Key, "withdraw_message", map[string]any{"number": busy, "id": id})
	if r.IsError || r.text(t) != "{}" || string(r.StructuredContent) != "{}" {
		t.Fatalf("withdraw_message: %+v (structured %s), want {} and {}", r, r.StructuredContent)
	}
	s.WaitState(t, busy, "idle")
}

// sameJSON reports whether the two documents hold the same JSON value.
func sameJSON(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return bytes.Equal(xa, ya)
}

func TestMCP_Errors(t *testing.T) {
	s := servertest.NewSessions(t, servertest.WithRecorder())
	mark := len(s.Recorder.Exchanges())
	call := func(name string, args map[string]any) answer {
		return rpc(t, s.Server, s.A.Key, "tools/call", map[string]any{"name": name, "arguments": args})
	}

	rpcError(t, "not json", post(t, s.Server, s.A.Key, []byte("not json")), "null", -32700, "parse error")
	rpcError(t, "resources/list", rpc(t, s.Server, s.A.Key, "resources/list", nil), "7", -32601, "method not found")
	rpcError(t, "an unknown tool", call("answer_decision", map[string]any{}), "7", -32602, "unknown tool answer_decision")
	rpcError(t, "no number", call("get_task", map[string]any{}), "7", -32602, "missing argument number")
	rpcError(t, "a string number", call("get_task", map[string]any{"number": "x"}), "7", -32602, "argument number must be an integer")
	rpcError(t, "a fraction", call("get_task", map[string]any{"number": 1.5}), "7", -32602, "argument number must be an integer")
	rpcError(t, "jsonrpc 1.0", post(t, s.Server, s.A.Key, []byte(`{"jsonrpc":"1.0","id":3,"method":"ping"}`)), "3", -32600, "invalid request")
	rpcError(t, "a number text", call("send_message", map[string]any{"number": 1, "text": 5}), "7", -32602, "argument text must be a string")
	if a := rpc(t, s.Server, "", "ping", nil); a.Status != http.StatusUnauthorized {
		t.Fatalf("no credential: status %d, want 401", a.Status)
	}
	for _, e := range s.Recorder.Exchanges()[mark:] {
		if e.Path != "/api/v1/mcp" {
			t.Fatalf("a refused call dispatched %s %s", e.Method, e.Path)
		}
	}

	reg := mcp.NewRegistry()
	if err := reg.Register(mcp.Tool{Name: "label", Description: "label", Method: http.MethodPost, Path: "/labels",
		InputSchema: mcp.Object(map[string]mcp.Property{
			"flag":   {Type: mcp.Boolean, Required: true},
			"labels": {Type: mcp.Strings, Required: true},
		})}); err != nil {
		t.Fatal(err)
	}
	h := &mcp.Handler{Registry: reg}
	rpcError(t, "a string for a boolean", serve(t, h, "tools/call", map[string]any{"name": "label",
		"arguments": map[string]any{"flag": "yes", "labels": []string{"a"}}}), "7", -32602, "argument flag must be a boolean")
	rpcError(t, "numbers for strings", serve(t, h, "tools/call", map[string]any{"name": "label",
		"arguments": map[string]any{"flag": true, "labels": []any{1}}}), "7", -32602, "argument labels must be an array of strings")
}

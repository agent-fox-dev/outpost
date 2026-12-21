package mcp_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// call is one tool call and the REST request it stands for.
type call struct {
	tool   string
	args   map[string]any
	method string
	path   string
	query  url.Values
	body   map[string]any
}

// uuids, times and measured durations differ between two servers doing
// the same things.
var (
	uuidRE = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	timeRE = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})`)
	// portRE: each server's git repository listens on a port of its own.
	portRE = regexp.MustCompile(`127\.0\.0\.1:\d+`)
	// durationRE: a turn's duration is measured, to the millisecond.
	durationRE = regexp.MustCompile(`"duration_ms":\d+`)
)

// normal is the JSON with its ids, times, ports and durations replaced.
func normal(t testing.TB, b []byte) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("not JSON: %s", b)
	}
	out, _ := json.Marshal(v)
	norm := uuidRE.ReplaceAllString(string(out), "<id>")
	norm = timeRE.ReplaceAllString(norm, "<time>")
	norm = durationRE.ReplaceAllString(norm, `"duration_ms":"<duration>"`)
	return portRE.ReplaceAllString(norm, "127.0.0.1:<port>")
}

// snapshot is what the server stores of the tasks and messages.
func snapshot(t testing.TB, s *servertest.Sessions) string {
	t.Helper()
	var b strings.Builder
	rows, err := s.DB().SqlDB.Query(`SELECT number, title, state, archived_at IS NOT NULL FROM outpost_tasks ORDER BY number`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n int64
		var title, state string
		var archived bool
		if err := rows.Scan(&n, &title, &state, &archived); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "task %d %q %s %v\n", n, title, state, archived)
	}
	rows.Close()
	rows, err = s.DB().SqlDB.Query(`SELECT text, mode, state FROM outpost_messages ORDER BY created_at, rowid`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var text, mode, state string
		if err := rows.Scan(&text, &mode, &state); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "message %q %s %s\n", text, mode, state)
	}
	rows.Close()
	return b.String()
}

// rest sends the call's REST request with the credential.
func rest(t testing.TB, s *servertest.Server, credential string, c call) *servertest.Response {
	t.Helper()
	path := "/api/v1" + c.path
	if len(c.query) > 0 {
		path += "?" + c.query.Encode()
	}
	if c.body == nil {
		return s.Do(t, c.method, path, credential, nil)
	}
	return s.Do(t, c.method, path, credential, c.body)
}

func TestTools_MatchTheirRoutes(t *testing.T) {
	viaMCP := servertest.NewSessions(t, servertest.WithRecorder())
	viaREST := servertest.NewSessions(t)
	both := func(f func(s *servertest.Sessions)) { f(viaMCP); f(viaREST) }

	ws := map[string]any{"workspace": "app", "agent": "claude-code", "model": "sonnet", "prompt": "sleep 2", "title": "the task"}
	steps := []struct {
		call
		// then runs on both servers after the step.
		then func(s *servertest.Sessions)
	}{
		{call: call{tool: "list_workspaces", args: map[string]any{}, method: "GET", path: "/workspaces"}},
		{call: call{tool: "get_workspace", args: map[string]any{"ref": "app"}, method: "GET", path: "/workspaces/app"}},
		{call: call{tool: "create_task", args: ws, method: "POST", path: "/tasks", body: ws},
			then: func(s *servertest.Sessions) { s.WaitState(t, 1, "working") }},
		{call: call{tool: "list_tasks", args: map[string]any{}, method: "GET", path: "/tasks"}},
		{call: call{tool: "get_task", args: map[string]any{"number": 1}, method: "GET", path: "/tasks/1"}},
		{call: call{tool: "send_message", args: map[string]any{"number": 1, "text": "later", "mode": "queue"},
			method: "POST", path: "/tasks/1/messages", body: map[string]any{"text": "later", "mode": "queue"}}},
		// withdraw_message: the id is each server's own; filled below.
		{call: call{tool: "withdraw_message", method: "DELETE"},
			then: func(s *servertest.Sessions) { s.WaitState(t, 1, "idle") }},
		{call: call{tool: "read_transcript", args: map[string]any{"number": 1, "after": 0, "limit": 50},
			method: "GET", path: "/tasks/1/transcript", query: url.Values{"after": {"0"}, "limit": {"50"}}}},
		{call: call{tool: "archive_task", args: map[string]any{"number": 1}, method: "POST", path: "/tasks/1/archive"}},
	}
	queued := func(s *servertest.Sessions) string {
		var id string
		if err := s.DB().SqlDB.QueryRow(`SELECT id FROM outpost_messages WHERE state = 'queued'`).Scan(&id); err != nil {
			t.Fatalf("reading the queued message: %v", err)
		}
		return id
	}
	for _, st := range steps {
		mcpCall, restCall := st.call, st.call
		if st.tool == "withdraw_message" {
			mid, rid := queued(viaMCP), queued(viaREST)
			mcpCall.args = map[string]any{"number": 1, "id": mid}
			mcpCall.path = "/tasks/1/messages/" + mid
			restCall.path = "/tasks/1/messages/" + rid
		}
		mark := len(viaMCP.Recorder.Exchanges())
		r := tool(t, viaMCP.Server, viaMCP.A.Key, st.tool, mcpCall.args)
		want := rest(t, viaREST.Server, viaREST.A.Key, restCall)
		if r.IsError || want.Status/100 != 2 {
			t.Fatalf("%s: tool %+v, REST status %d: %s", st.tool, r, want.Status, want.Body)
		}
		wantBody := bytes.TrimSpace(want.Body)
		if len(wantBody) == 0 {
			wantBody = []byte("{}")
		}
		if got, w := normal(t, r.StructuredContent), normal(t, wantBody); got != w {
			t.Fatalf("%s: structuredContent %s, REST body %s", st.tool, got, w)
		}
		var dispatched []servertest.Exchange
		for _, e := range viaMCP.Recorder.Exchanges()[mark:] {
			if e.Path != "/api/v1/mcp" {
				dispatched = append(dispatched, e)
			}
		}
		if len(dispatched) != 1 || dispatched[0].Method != mcpCall.method || dispatched[0].Path != "/api/v1"+mcpCall.path {
			t.Fatalf("%s dispatched %+v, want one %s /api/v1%s", st.tool, dispatched, mcpCall.method, mcpCall.path)
		}
		if st.then != nil {
			both(st.then)
		}
		if a, b := snapshot(t, viaMCP), snapshot(t, viaREST); a != b {
			t.Fatalf("after %s the stores differ:\nMCP:\n%s\nREST:\n%s", st.tool, a, b)
		}
	}

	l := toolsList(t, rpc(t, viaMCP.Server, viaMCP.A.Key, "tools/list", nil))
	for _, tl := range l.Tools {
		for name, p := range tl.InputSchema.Properties {
			want := "string"
			switch {
			case name == "number" || name == "after" || name == "limit" || name == "in_minutes" || name == "every_minutes":
				want = "integer"
			case tl.Name == "cancel_checkin" && name == "id":
				want = "integer"
			case tl.Name == "request_human" && name == "options":
				want = "array"
			case tl.Name == "create_item" && name == "issue":
				want = "integer"
			case name == "plan" || name == "plan_approval" || name == "mine":
				want = "boolean"
			}
			if p.Type != want {
				t.Fatalf("%s.%s is %s, want %s", tl.Name, name, p.Type, want)
			}
		}
	}
}

func TestTools_SameAuthorizationAsREST(t *testing.T) {
	viaMCP := servertest.NewSessions(t)
	viaREST := servertest.NewSessions(t)
	type caller struct{ mcp, rest string }
	outsider := func(s *servertest.Sessions) string { _, k := s.SignIn(t, "zed", "zed@example.com"); return k }
	callers := []caller{
		{viaMCP.A.Key, viaREST.A.Key},
		{viaMCP.B.Key, viaREST.B.Key},
		{outsider(viaMCP), outsider(viaREST)},
	}
	// Task 1 is A's, task 2 is B's, on both servers.
	for _, s := range []*servertest.Sessions{viaMCP, viaREST} {
		s.CreateTask(t, s.A.Key, "say 1")
		s.CreateTask(t, s.B.Key, "say 1")
		s.WaitState(t, 1, "idle")
		s.WaitState(t, 2, "idle")
	}
	const missing = "6f1c1d1e-0000-4000-8000-000000000000"
	calls := func(n int64) []call {
		p := fmt.Sprintf("/tasks/%d", n)
		create := map[string]any{"workspace": "app", "agent": "claude-code", "model": "sonnet", "prompt": "say 1"}
		return []call{
			{tool: "list_workspaces", args: map[string]any{}, method: "GET", path: "/workspaces"},
			{tool: "get_workspace", args: map[string]any{"ref": "app"}, method: "GET", path: "/workspaces/app"},
			{tool: "create_task", args: create, method: "POST", path: "/tasks", body: create},
			{tool: "list_tasks", args: map[string]any{}, method: "GET", path: "/tasks"},
			{tool: "get_task", args: map[string]any{"number": n}, method: "GET", path: p},
			{tool: "read_transcript", args: map[string]any{"number": n}, method: "GET", path: p + "/transcript"},
			{tool: "send_message", args: map[string]any{"number": n, "text": "say 1", "mode": "queue"}, method: "POST",
				path: p + "/messages", body: map[string]any{"text": "say 1", "mode": "queue"}},
			{tool: "withdraw_message", args: map[string]any{"number": n, "id": missing}, method: "DELETE", path: p + "/messages/" + missing},
			{tool: "archive_task", args: map[string]any{"number": n}, method: "POST", path: p + "/archive"},
		}
	}
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.Int64Range(1, 2).Draw(rt, "task")
		c := rapid.SampledFrom(calls(n)).Draw(rt, "tool")
		who := rapid.SampledFrom(callers).Draw(rt, "caller")
		credMCP, credREST := who.mcp, who.rest
		if rapid.Bool().Draw(rt, "pat") {
			// apikit refuses a PAT without a permission.
			scopes := rapid.SliceOfNDistinct(rapid.SampledFrom(servertest.OutpostScopes), 1, -1, func(s string) string { return s }).Draw(rt, "scopes")
			credMCP = viaMCP.CreatePAT(t, credMCP, scopes...)
			credREST = viaREST.CreatePAT(t, credREST, scopes...)
		}
		want := rest(t, viaREST.Server, credREST, c)
		r := tool(t, viaMCP.Server, credMCP, c.tool, c.args)
		ok := want.Status/100 == 2
		if r.IsError == ok {
			rt.Fatalf("%s: isError %v, REST status %d: %s; tool %+v", c.tool, r.IsError, want.Status, want.Body, r)
		}
		if !ok && r.text(t) != want.ErrorMessage() {
			rt.Fatalf("%s: error %q, REST %q", c.tool, r.text(t), want.ErrorMessage())
		}
		if !slices.Contains([]string{"create_task", "send_message"}, c.tool) {
			return
		}
		// What the calls start settles on both servers before the next.
		for _, s := range []*servertest.Sessions{viaMCP, viaREST} {
			waitQuiet(t, s)
		}
	})
}

// waitQuiet waits until no task of the server is starting or working.
func waitQuiet(t testing.TB, s *servertest.Sessions) {
	t.Helper()
	for range 1000 {
		var busy int
		if err := s.DB().SqlDB.QueryRow(
			`SELECT COUNT(*) FROM outpost_tasks WHERE state IN ('queued', 'starting', 'working')`).Scan(&busy); err != nil {
			t.Fatal(err)
		}
		if busy == 0 {
			return
		}
		sleep()
	}
	t.Fatal("tasks still busy after 20 s")
}

package sessions_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// rows counts the rows a refused request could have written.
func rows(t testing.TB, s *servertest.Server) string {
	t.Helper()
	var tasks, messages, pats int
	if err := s.DB().SqlDB.QueryRow(`SELECT (SELECT COUNT(*) FROM outpost_tasks), (SELECT COUNT(*) FROM outpost_messages),
		(SELECT COUNT(*) FROM pats)`).Scan(&tasks, &messages, &pats); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%d tasks, %d messages, %d PATs", tasks, messages, pats)
}

func TestSessionToken_LimitedToItsTask(t *testing.T) {
	s := servertest.NewSessions(t)
	one := s.CreateTask(t, s.A.Key, "say 1")
	two := s.CreateTask(t, s.A.Key, "say 1")
	s.WaitState(t, one, "idle")
	s.WaitState(t, two, "idle")
	if one != 1 || two != 2 {
		t.Fatalf("tasks %d and %d, want 1 and 2", one, two)
	}
	tok := tokenOf(t, s, 1)
	const limited = "this token is limited to task 1"
	wsID := s.WorkspaceID(t)

	for _, tc := range []struct {
		method, path string
		body         any
		status       int
	}{
		{"GET", "/api/v1/tasks/1", nil, 200},
		{"GET", "/api/v1/tasks/2", nil, 403},
		{"POST", "/api/v1/tasks/2/messages", map[string]any{"text": "hi"}, 403},
		{"POST", "/api/v1/tasks", map[string]any{"workspace": "app", "agent": "claude-code", "model": "sonnet", "prompt": "hi"}, 403},
		{"GET", "/api/v1/tasks", nil, 403},
		{"GET", "/api/v1/workspaces", nil, 200},
		{"GET", "/api/v1/workspaces/" + wsID, nil, 200},
		{"GET", "/api/v1/workspaces/" + wsID + "/issues", nil, 403},
		{"GET", "/api/v1/me/accounts", nil, 403},
		{"POST", "/api/v1/user/tokens", map[string]any{"name": "more", "permissions": []string{"tasks:read"}}, 403},
		{"GET", "/api/v1/user", nil, 403},
	} {
		before := rows(t, s.Server)
		r := s.Do(t, tc.method, tc.path, tok, tc.body)
		if r.Status != tc.status || (tc.status == 403 && r.ErrorMessage() != limited) {
			t.Fatalf("%s %s: status %d %q, want %d (%s)", tc.method, tc.path, r.Status, r.ErrorMessage(), tc.status, r.Body)
		}
		if after := rows(t, s.Server); after != before {
			t.Fatalf("%s %s changed the store: %s, then %s", tc.method, tc.path, before, after)
		}
	}

	// The event stream: only its own task's.
	for _, tc := range []struct {
		query  string
		status int
	}{{"?task=1", 200}, {"", 403}, {"?task=2", 403}} {
		c := eventsStream(t, s, tok, tc.query)
		if c != tc.status {
			t.Fatalf("GET /api/v1/events%s: status %d, want %d", tc.query, c, tc.status)
		}
	}

	// A tool call is dispatched through the same limit.
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "get_task", "arguments": map[string]any{"number": 2}}})
	r := s.DoRaw(t, http.MethodPost, "/api/v1/mcp", tok, b)
	var a struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	r.JSON(t, &a)
	if r.Status != 200 || !a.Result.IsError || len(a.Result.Content) != 1 || a.Result.Content[0].Text != limited {
		t.Fatalf("get_task 2 through MCP: status %d: %s", r.Status, r.Body)
	}

	// The credential decides, not the header's form.
	if r := s.Do(t, http.MethodGet, "/api/v1/tasks/2", "Bearer "+tok, nil); r.Status != 403 || r.ErrorMessage() != limited {
		t.Fatalf("Bearer Bearer <tok>: status %d %q, want 403 %q", r.Status, r.ErrorMessage(), limited)
	}
}

// eventsStream opens GET /api/v1/events with the query and answers its
// status, closing it at once.
func eventsStream(t testing.TB, s *servertest.Sessions, credential, query string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+"/api/v1/events"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+credential)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

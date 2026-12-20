package mcp_test

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/mcp"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

func sleep() { time.Sleep(20 * time.Millisecond) }

const msgDecisions = "decisions are answered by people, not through MCP"

func TestRegister_RefusesDecisionRoutes(t *testing.T) {
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/decisions/{id}/answer"},
		{http.MethodPost, "/api/v1/items/{n}/decisions/{id}"},
		{http.MethodPut, "/decisions"},
	} {
		reg := mcp.NewRegistry()
		err := reg.Register(mcp.Tool{Name: "answer", Description: "answers", Method: route.method, Path: route.path,
			InputSchema: mcp.Object(nil)})
		if err == nil || err.Error() != msgDecisions {
			t.Fatalf("%s %s: error %v, want %q", route.method, route.path, err, msgDecisions)
		}
		if l := toolsList(t, serve(t, &mcp.Handler{Registry: reg}, "tools/list", nil)); len(l.Tools) != 0 {
			t.Fatalf("%s %s: tools/list holds %+v", route.method, route.path, l.Tools)
		}
	}

	// Any answer route is a person's, whatever its resource.
	for _, path := range []string{"/requests/{id}/answer", "/api/v1/items/{n}/answer"} {
		reg := mcp.NewRegistry()
		err := reg.Register(mcp.Tool{Name: "answer", Description: "answers", Method: http.MethodPost, Path: path,
			InputSchema: mcp.Object(nil)})
		if err == nil || err.Error() != "answers come from people, not through MCP" {
			t.Fatalf("POST %s: error %v, want %q", path, err, "answers come from people, not through MCP")
		}
	}

	reg := mcp.NewRegistry()
	ok := mcp.Tool{Name: "fetch", Description: "fetches", Method: http.MethodGet, Path: "/things", InputSchema: mcp.Object(nil)}
	if err := reg.Register(ok); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(ok); err == nil || err.Error() != "tool fetch exists" {
		t.Fatalf("a second fetch: error %v, want \"tool fetch exists\"", err)
	}

	func() {
		defer func() {
			r := recover()
			if err, _ := r.(error); err == nil || err.Error() != msgDecisions {
				t.Fatalf("MustRegister of a decision route: recovered %v, want %q", r, msgDecisions)
			}
		}()
		mcp.MustRegister(mcp.Tool{Name: "answer_decision", Description: "answers", Method: http.MethodPost,
			Path: "/decisions/{id}/answer", InputSchema: mcp.Object(nil)})
	}()

	nine := []string{"archive_task", "create_task", "get_task", "get_workspace", "list_tasks",
		"list_workspaces", "read_transcript", "send_message", "withdraw_message"}
	count := func() map[string]int {
		out := map[string]int{}
		for _, tl := range mcp.Default.Tools() {
			out[tl.Name]++
		}
		return out
	}
	servertest.New(t)
	servertest.New(t)
	got := count()
	for _, name := range nine {
		if got[name] != 1 {
			t.Fatalf("mcp.Default holds %s %d times after two servers, want once: %v", name, got[name], got)
		}
	}
	if got["answer_decision"] != 0 || slices.ContainsFunc(mcp.Default.Tools(), func(tl mcp.Tool) bool { return tl.Name == "answer_decision" }) {
		t.Fatal("a refused tool is in mcp.Default")
	}
}

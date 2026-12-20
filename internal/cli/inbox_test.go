package cli_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// asking is a server where ada's task 1 asks people, with its session
// token.
type asking struct {
	*servertest.Sessions
	clock *servertest.Clock
	tok   string
}

func newAsking(t *testing.T) *asking {
	t.Helper()
	clk := servertest.NewClock()
	s := servertest.NewSessions(t, servertest.WithRecorder(), servertest.WithClock(clk),
		servertest.WithOptions(func(o *server.Options) { o.NotifyTick = 50 * time.Millisecond }))
	a := &asking{Sessions: s, clock: clk}
	s.CreateTask(t, s.A.Key, "hello")
	s.WaitState(t, 1, "idle")
	path := filepath.Join(s.Local.VolumeDir("outpost-task-1"), "home", ".outpost", "token")
	for deadline := time.Now().Add(20 * time.Second); a.tok == "" && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		b, _ := os.ReadFile(path)
		a.tok = strings.TrimSpace(string(b))
	}
	if a.tok == "" {
		t.Fatal("no session token")
	}
	return a
}

// ask makes task 1 ask its owner and answers the request's id.
func (a *asking) ask(t *testing.T, body map[string]any) string {
	t.Helper()
	r := a.Do(t, http.MethodPost, "/api/v1/tasks/1/requests", a.tok, body)
	var v struct {
		ID string `json:"id"`
	}
	r.JSON(t, &v)
	if r.Status != http.StatusCreated {
		t.Fatalf("asking: status %d: %s", r.Status, r.Body)
	}
	return v.ID
}

// decide creates a decision of task 1.
func (a *asking) decide(t *testing.T, n decisions.New) string {
	t.Helper()
	ctx := clock.With(context.Background(), a.clock.Now)
	var d decisions.Decision
	if err := events.WithTx(ctx, a.DB().SqlDB, func(tx *sql.Tx) (err error) {
		d, err = decisions.Create(ctx, tx, n)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return d.ID
}

func TestInboxCommands_CallTheirEndpoints(t *testing.T) {
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	a := newAsking(t)
	key := a.A.Key
	withWebhook := func(t *testing.T) {
		if r := a.Do(t, http.MethodPatch, "/api/v1/me/notifications", key, map[string]any{"webhook": map[string]any{"url": "https://h.example/x"}}); r.Status != 200 {
			t.Fatalf("setting a webhook: status %d", r.Status)
		}
	}
	cases := []struct {
		name  string
		setup func(t *testing.T) fixture
	}{
		{"inbox", func(t *testing.T) fixture {
			id := a.ask(t, map[string]any{"kind": "question", "question": "Why?"})
			return fixture{args: []string{"inbox"}, key: key, method: http.MethodGet, path: "/api/v1/me/inbox", names: id}
		}},
		{"answer", func(t *testing.T) fixture {
			id := a.ask(t, map[string]any{"kind": "confirm", "question": "Go?"})
			return fixture{args: []string{"answer", id, "yes"}, key: key, method: http.MethodPost, path: "/api/v1/requests/" + id + "/answer",
				body: `{"answer":"yes"}`, names: "answered " + id}
		}},
		{"decide", func(t *testing.T) fixture {
			id := a.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Plan"})
			return fixture{args: []string{"decide", id, "approve", "--comment", "ok"}, key: key, method: http.MethodPost,
				path: "/api/v1/decisions/" + id + "/answer", body: `{"option":"approve","comment":"ok"}`, names: "decided " + id + ": approve"}
		}},
		{"decisions show", func(t *testing.T) fixture {
			id := a.decide(t, decisions.New{Kind: "policy", TaskNumber: 1, Title: "Adopt the policy?"})
			return fixture{args: []string{"decisions", "show", id}, key: key, method: http.MethodGet, path: "/api/v1/decisions/" + id,
				names: "Adopt the policy?\nopen options: adopt, recheck"}
		}},
		{"notifications show", func(*testing.T) fixture {
			return fixture{args: []string{"notifications", "show"}, key: key, method: http.MethodGet, path: "/api/v1/me/notifications",
				names: "request browser on"}
		}},
		{"notifications set --webhook --types", func(*testing.T) fixture {
			return fixture{args: []string{"notifications", "set", "--webhook", "https://h", "--types", "decision,request"}, key: key,
				method: http.MethodPatch, path: "/api/v1/me/notifications", body: `{"webhook":{"url":"https://h","types":["decision","request"]}}`,
				names: "webhook https://h decision,request"}
		}},
		{"notifications set --browser-off", func(*testing.T) fixture {
			return fixture{args: []string{"notifications", "set", "--browser-off", "decision"}, key: key,
				method: http.MethodPatch, path: "/api/v1/me/notifications", body: `{"browser":{"decision":false}}`, names: "decision browser off"}
		}},
		{"notifications set --browser-on", func(*testing.T) fixture {
			return fixture{args: []string{"notifications", "set", "--browser-on", "decision"}, key: key,
				method: http.MethodPatch, path: "/api/v1/me/notifications", body: `{"browser":{"decision":true}}`, names: "decision browser on"}
		}},
		{"notifications set --types", func(t *testing.T) fixture {
			withWebhook(t)
			return fixture{args: []string{"notifications", "set", "--types", "request"}, key: key,
				method: http.MethodPatch, path: "/api/v1/me/notifications", body: `{"webhook":{"types":["request"]}}`, names: "webhook https://h.example/x request"}
		}},
		{"notifications set --no-webhook", func(t *testing.T) fixture {
			withWebhook(t)
			return fixture{args: []string{"notifications", "set", "--no-webhook"}, key: key,
				method: http.MethodPatch, path: "/api/v1/me/notifications", body: `{"webhook":null}`, names: "webhook none"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkCommand(t, a.Server, tc.setup) })
	}

	// The plain inbox: one line per ask under its heading.
	if _, err := a.DB().SqlDB.Exec(`UPDATE outpost_asks SET state = 'cancelled'`); err != nil {
		t.Fatal(err)
	}
	q := a.ask(t, map[string]any{"kind": "question", "question": "Which way?"})
	ap := a.decide(t, decisions.New{Kind: "approval", TaskNumber: 1, Title: "Approve it", To: a.B.ID})
	code, stdout, _ := run(t, a.URL, key, "inbox")
	want := fmt.Sprintf("Needs you\n%s request task 1: Which way?\nWaiting on\n%s decision task 1: Approve it (waiting on bob)\n", q, ap)
	if code != 0 || stdout != want {
		t.Fatalf("exit code %d, the plain inbox:\n%s\nwant:\n%s", code, stdout, want)
	}
}

func TestInboxCommands_Errors(t *testing.T) {
	t.Setenv("AK_CONFIG_DIR", t.TempDir())
	a := newAsking(t)
	d := a.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Plan"})
	if code, out, _ := run(t, a.URL, a.A.Key, "decide", d, "approve"); code != 0 {
		t.Fatalf("the first decide: exit %d %s", code, out)
	}
	if code, out, _ := run(t, a.URL, a.A.Key, "decide", d, "revise"); code != 1 || !strings.Contains(out, "decision already answered") {
		t.Fatalf("deciding twice: exit %d %q", code, out)
	}
	q := a.ask(t, map[string]any{"kind": "choice", "question": "Which?", "options": []string{"a", "b"}})
	if code, out, _ := run(t, a.URL, a.A.Key, "answer", q, "c"); code != 1 || !strings.Contains(out, "answer must be one of: a, b") {
		t.Fatalf("answering with a choice not offered: exit %d %q", code, out)
	}
	if code, _, _ := run(t, a.URL, a.A.Key, "decide", d); code != 2 {
		t.Fatalf("decide without an option: exit %d, want 2", code)
	}
}

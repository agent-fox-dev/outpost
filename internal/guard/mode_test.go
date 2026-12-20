package guard_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/guard"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// eventually polls cond every 20 ms for up to 20 s.
func eventually(t testing.TB, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("after 20 s: %s", what)
}

// modes is a server whose members A and B hold claude-code accounts and
// A a codex account too.
type modes struct {
	*servertest.Sessions
}

func newModes(t *testing.T, opts ...servertest.Option) *modes {
	t.Helper()
	s := servertest.NewSessions(t, opts...)
	s.ConnectAccount(t, s.A.Key, "codex", "api_key", "ada-codex")
	return &modes{s}
}

// create posts a task with the fields over the defaults and answers the
// response.
func (m *modes) create(t *testing.T, fields map[string]any) *servertest.Response {
	t.Helper()
	body := map[string]any{"workspace": m.Workspace, "agent": "claude-code", "model": "sonnet", "prompt": "hello"}
	for k, v := range fields {
		body[k] = v
	}
	return m.Do(t, http.MethodPost, "/api/v1/tasks", m.A.Key, body)
}

// modeOf answers the mode of the task view.
func modeOf(t *testing.T, r *servertest.Response) string {
	t.Helper()
	var v struct {
		Mode string `json:"mode"`
	}
	r.JSON(t, &v)
	return v.Mode
}

// stored answers task n's stored mode.
func (m *modes) stored(t *testing.T, n int64) string {
	t.Helper()
	var mode string
	if err := m.DB().SqlDB.QueryRow(`SELECT mode FROM outpost_tasks WHERE number = ?`, n).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	return mode
}

// token waits for task n's session token.
func (m *modes) token(t *testing.T, n int64) string {
	t.Helper()
	path := filepath.Join(m.Local.VolumeDir("outpost-task-"+itoa(n)), "home", ".outpost", "token")
	var tok string
	eventually(t, "the session token", func() bool {
		b, _ := os.ReadFile(path)
		tok = strings.TrimSpace(string(b))
		return tok != ""
	})
	return tok
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestMode_Set(t *testing.T) {
	t.Parallel()
	m := newModes(t)
	for _, tc := range []struct {
		fields map[string]any
		want   string
	}{
		{map[string]any{}, "auto"},
		{map[string]any{"agent": "codex"}, "full"},
		{map[string]any{"mode": "full"}, "full"},
		{map[string]any{"agent": "codex", "mode": "full"}, "full"},
		{map[string]any{"mode": "auto"}, "auto"},
	} {
		r := m.create(t, tc.fields)
		if r.Status != http.StatusCreated || modeOf(t, r) != tc.want {
			t.Fatalf("creating %v: status %d, mode %q, want %s: %s", tc.fields, r.Status, modeOf(t, r), tc.want, r.Body)
		}
	}
	r := m.Do(t, http.MethodPatch, "/api/v1/tasks/1", m.A.Key, map[string]any{"mode": "full"})
	if r.Status != http.StatusOK || modeOf(t, r) != "full" || m.stored(t, 1) != "full" {
		t.Fatalf("PATCH mode full: status %d %s", r.Status, r.Body)
	}
	if r := m.Do(t, http.MethodGet, "/api/v1/tasks/1", m.A.Key, nil); modeOf(t, r) != "full" {
		t.Fatalf("GET after the PATCH: %s", r.Body)
	}
	if r := m.Do(t, http.MethodPatch, "/api/v1/tasks/1", m.B.Key, map[string]any{"mode": "auto"}); r.Status != http.StatusNotFound ||
		r.ErrorMessage() != "task not found" || m.stored(t, 1) != "full" {
		t.Fatalf("another member's PATCH: status %d %q", r.Status, r.ErrorMessage())
	}
}

func TestMode_Rejects(t *testing.T) {
	t.Parallel()
	m := newModes(t)
	const badMode, codexAuto = "mode must be auto or full", "auto mode needs claude-code; codex runs in full mode"
	for _, tc := range []struct {
		fields map[string]any
		msg    string
	}{
		{map[string]any{"mode": "safe"}, badMode},
		{map[string]any{"mode": 1}, badMode},
		{map[string]any{"agent": "codex", "mode": "auto"}, codexAuto},
	} {
		if r := m.create(t, tc.fields); r.Status != http.StatusBadRequest || r.ErrorMessage() != tc.msg {
			t.Fatalf("creating %v: status %d %q, want 400 %q", tc.fields, r.Status, r.ErrorMessage(), tc.msg)
		}
	}
	var n int
	_ = m.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_tasks`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d tasks were created", n)
	}
	m.create(t, map[string]any{"prompt": "sleep 30"})
	m.create(t, map[string]any{"agent": "codex"})
	if r := m.Do(t, http.MethodPatch, "/api/v1/tasks/1", m.A.Key, map[string]any{"mode": "safe"}); r.Status != http.StatusBadRequest ||
		r.ErrorMessage() != badMode || m.stored(t, 1) != "auto" {
		t.Fatalf("PATCH mode safe: status %d %q", r.Status, r.ErrorMessage())
	}
	if r := m.Do(t, http.MethodPatch, "/api/v1/tasks/2", m.A.Key, map[string]any{"mode": "auto"}); r.Status != http.StatusBadRequest ||
		r.ErrorMessage() != codexAuto || m.stored(t, 2) != "full" {
		t.Fatalf("PATCH a codex task to auto: status %d %q", r.Status, r.ErrorMessage())
	}
	tok := m.token(t, 1)
	if r := m.Do(t, http.MethodPatch, "/api/v1/tasks/1", tok, map[string]any{"mode": "full"}); r.Status != http.StatusForbidden ||
		r.ErrorMessage() != "a session cannot change its task's settings" || m.stored(t, 1) != "auto" {
		t.Fatalf("PATCH with the session token: status %d %q", r.Status, r.ErrorMessage())
	}
}

func TestMode_AppliesFromNextTurn(t *testing.T) {
	t.Parallel()
	m := newModes(t)
	if r := m.create(t, map[string]any{"mode": "full", "prompt": "sleep 2"}); r.Status != http.StatusCreated {
		t.Fatalf("creating: status %d %s", r.Status, r.Body)
	}
	ctx := context.Background()
	turnOf := func() (int64, string) {
		turn, mode, err := guard.TurnOf(ctx, m.DB().SqlDB, 1)
		if err != nil {
			t.Fatal(err)
		}
		return turn, mode
	}
	eventually(t, "the first turn", func() bool { turn, _ := turnOf(); return turn == 1 })
	if r := m.Do(t, http.MethodPatch, "/api/v1/tasks/1", m.A.Key, map[string]any{"mode": "auto"}); r.Status != http.StatusOK {
		t.Fatalf("PATCH during the turn: status %d %s", r.Status, r.Body)
	}
	if turn, mode := turnOf(); turn != 1 || mode != "full" {
		t.Fatalf("during the turn: turn %d mode %s, want 1 full", turn, mode)
	}
	m.WaitState(t, 1, "idle")
	if turn, mode := turnOf(); turn != 1 || mode != "full" {
		t.Fatalf("after the turn: turn %d mode %s, want 1 full", turn, mode)
	}
	m.SendMessage(t, m.A.Key, 1, "hello again", "queue")
	eventually(t, "the second turn", func() bool { turn, _ := turnOf(); return turn == 2 })
	if turn, mode := turnOf(); turn != 2 || mode != "auto" {
		t.Fatalf("the next turn: turn %d mode %s, want 2 auto", turn, mode)
	}
}

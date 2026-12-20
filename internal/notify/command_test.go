package notify_test

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/workspaces"
)

// lines reads the file's lines, none for a missing file.
func lines(t testing.TB, path string) []string {
	t.Helper()
	fh, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	var out []string
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		out = append(out, sc.Text())
	}
	return out
}

func TestNotifyCommand(t *testing.T) {
	t.Parallel()
	t.Run("writes each event once", func(t *testing.T) {
		t.Parallel()
		out := filepath.Join(t.TempDir(), "out")
		f := newFixture(t, func(o *server.Options) { o.NotifyCommand = "cat >> " + out })
		if r := f.Do(t, http.MethodPost, "/api/v1/tasks/1/requests", f.tok, map[string]any{"kind": "question", "question": "No line?"}); r.Status != 201 {
			t.Fatalf("asking: status %d", r.Status)
		}
		f.TurnWorkspaceRed(t)
		var wsID string
		_ = f.DB().SqlDB.QueryRow(`SELECT id FROM outpost_workspaces WHERE name = ?`, f.Workspace).Scan(&wsID)
		f.tx(t, func(ctx context.Context, tx *sql.Tx) error { return workspaces.SetState(ctx, tx, wsID, "held", "weak") })
		d := f.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Decide"})
		eventually(t, "three lines", func() bool { return len(lines(t, out)) >= 3 })
		time.Sleep(300 * time.Millisecond)
		got := lines(t, out)
		if len(got) != 3 {
			t.Fatalf("the command wrote %d lines: %q", len(got), got)
		}
		raw, _ := os.ReadFile(out)
		if !strings.HasSuffix(string(raw), "}\n") {
			t.Fatalf("the output does not end in a newline: %q", raw)
		}
		// The deliveries run side by side: each type once, in any order.
		byType := map[string]map[string]any{}
		for i, line := range got {
			var e map[string]any
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				t.Fatalf("line %d is not JSON: %q", i, line)
			}
			if e["event_id"] == nil || e["title"] == nil || e["body"] == nil || e["link"] == nil || e["created_at"] == nil || len(e) != 6 {
				t.Fatalf("line %d is %v", i, e)
			}
			byType[e["type"].(string)] = e
		}
		if len(byType) != 3 || byType["workspace_red"] == nil || byType["workspace_held"] == nil || byType["decision"] == nil {
			t.Fatalf("the lines' types: %q", got)
		}
		if last := byType["decision"]; last["link"] != "/decisions/"+d.ID || last["title"] != "Decision: Decide" {
			t.Fatalf("the decision's line is %v", last)
		}
	})
	t.Run("exit 3", func(t *testing.T) {
		t.Parallel()
		attempts := filepath.Join(t.TempDir(), "attempts")
		f := newFixture(t, func(o *server.Options) { o.NotifyCommand = "echo x >> " + attempts + "; exit 3" })
		f.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Fails"})
		var id string
		eventually(t, "the event", func() bool {
			_ = f.DB().SqlDB.QueryRow(`SELECT id FROM outpost_notify_events WHERE type = 'decision'`).Scan(&id)
			return id != ""
		})
		f.attemptsAt(t, func() int { return len(lines(t, attempts)) }, "event "+id+" to command failed: exit status 3")
	})
	t.Run("killed after 30 s", func(t *testing.T) {
		t.Parallel()
		attempts := filepath.Join(t.TempDir(), "attempts")
		f := newFixture(t, func(o *server.Options) { o.NotifyCommand = "echo x >> " + attempts + "; sleep 60" })
		f.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Slow"})
		eventually(t, "the attempt", func() bool { return len(lines(t, attempts)) == 1 })
		began := time.Now()
		deadline := time.Now().Add(40 * time.Second)
		for f.count(t, `SELECT attempts FROM outpost_deliveries WHERE target = 'command'`) != 1 {
			if time.Now().After(deadline) {
				t.Fatal("the command was not killed after 40 s")
			}
			time.Sleep(100 * time.Millisecond)
		}
		if took := time.Since(began); took < 29*time.Second || took > 33*time.Second {
			t.Fatalf("the command was killed after %v, want 30 s", took)
		}
		var lastError, state string
		_ = f.DB().SqlDB.QueryRow(`SELECT last_error, state FROM outpost_deliveries WHERE target = 'command'`).Scan(&lastError, &state)
		if lastError != "timed out after 30s" || state != "pending" {
			t.Fatalf("after the kill: %s %q", state, lastError)
		}
		f.clock.Advance(time.Minute)
		eventually(t, "the retry", func() bool { return len(lines(t, attempts)) == 2 })
	})
}

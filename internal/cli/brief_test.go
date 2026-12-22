package cli_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/events"
)

// briefFixture is a NewShared server that records every exchange, with
// an idle task of A on its Git workspace.
type briefFixture struct {
	*shareFixture
	task      int64
	decisions int
}

func newBriefFixture(t *testing.T) *briefFixture {
	t.Helper()
	f := &briefFixture{shareFixture: newShareFixture(t)}
	f.task = f.idleTask(t, "say hi")
	// A turn on A's account spent 150 tokens.
	if _, err := f.DB().SqlDB.Exec(`INSERT INTO outpost_turn_usage (task_number, turn, user_id, account_id, input_tokens,
		output_tokens, created_at) VALUES (?, 1, ?, 'acct', 120, 30, ?)`, f.task, f.A.ID,
		time.Now().UTC().Add(-time.Minute).Format("2006-01-02T15:04:05.000Z")); err != nil {
		t.Fatal(err)
	}
	return f
}

// tx runs fn in a transaction of the server's database.
func (f *briefFixture) tx(t *testing.T, fn func(tx *sql.Tx) error) {
	t.Helper()
	if err := events.WithTx(context.Background(), f.DB().SqlDB, fn); err != nil {
		t.Fatal(err)
	}
}

// decision stores an open plan decision of A's task, as its agent asks,
// and answers its id. The first is titled "Use tabs?", the later ones
// "Use tabs N?", so that the rules they record are files of their own.
func (f *briefFixture) decision(t *testing.T) string {
	t.Helper()
	f.decisions++
	title := "Use tabs?"
	if f.decisions > 1 {
		title = fmt.Sprintf("Use tabs %d?", f.decisions)
	}
	var id string
	f.tx(t, func(tx *sql.Tx) error {
		d, err := decisions.Create(context.Background(), tx, decisions.New{Kind: "plan", TaskNumber: f.task,
			Title: title, Body: "Pick one."})
		id = d.ID
		return err
	})
	return id
}

// request stores an open confirm request of A's task to A and answers
// its id.
func (f *briefFixture) request(t *testing.T) string {
	t.Helper()
	var id string
	f.tx(t, func(tx *sql.Tx) error {
		a, err := asks.CreateRequest(context.Background(), tx, asks.RequestSpec{TaskNumber: f.task, Kind: "confirm",
			Question: "Keep the flags short?", To: f.A.ID})
		id = a.ID
		return err
	})
	return id
}

// approvedRule records A's answer to a new decision as a decision rule,
// approves it in the database and answers its id.
func (f *briefFixture) approvedRule(t *testing.T) string {
	t.Helper()
	r := f.Do(t, http.MethodPost, "/api/v1/decisions/"+f.decision(t)+"/answer", f.A.Key,
		map[string]any{"option": "approve", "record": map[string]any{"form": "decision"}})
	var v struct {
		Rule struct {
			ID json.Number `json:"id"`
		} `json:"rule"`
	}
	r.JSON(t, &v)
	if r.Status != http.StatusOK || v.Rule.ID == "" {
		t.Fatalf("recording a rule: %d %s", r.Status, r.Body)
	}
	if _, err := f.DB().SqlDB.Exec(`UPDATE outpost_rules SET state = 'approved' WHERE id = ?`, v.Rule.ID.String()); err != nil {
		t.Fatal(err)
	}
	return v.Rule.ID.String()
}

func TestBriefCommands(t *testing.T) {
	// Serial: the fixture sets AK_CONFIG_DIR with t.Setenv, as the CLI reads it.
	f := newBriefFixture(t)
	cases := []struct {
		name  string
		setup func(t *testing.T) fixture
	}{
		{"decide --record", func(t *testing.T) fixture {
			id := f.decision(t)
			return fixture{args: []string{"decide", id, "approve", "--record", "adr"}, key: f.A.Key, method: http.MethodPost,
				path: "/api/v1/decisions/" + id + "/answer", body: `{"option":"approve","record":{"form":"adr"}}`,
				names: ": docs/adr/00"}
		}},
		{"answer --record", func(t *testing.T) fixture {
			id := f.request(t)
			return fixture{args: []string{"answer", id, "yes", "--record", "steering"}, key: f.A.Key, method: http.MethodPost,
				path: "/api/v1/requests/" + id + "/answer", body: `{"answer":"yes","record":{"form":"steering"}}`,
				names: ": .specs/steering.md"}
		}},
		{"brief", func(*testing.T) fixture {
			return fixture{args: []string{"brief"}, key: f.A.Key, method: http.MethodGet, path: "/api/v1/me/brief",
				names: "Needs you: "}
		}},
		{"brief set", func(*testing.T) fixture {
			return fixture{args: []string{"brief", "set", "--time", "08:30", "--tz", "Europe/Berlin"}, key: f.A.Key,
				method: http.MethodPatch, path: "/api/v1/me/brief", body: `{"time":"08:30","tz":"Europe/Berlin"}`,
				names: "08:30 Europe/Berlin"}
		}},
		{"stats", func(*testing.T) fixture {
			return fixture{args: []string{"stats"}, key: f.A.Key, method: http.MethodGet, path: "/api/v1/stats",
				query: "days=7", names: "tasks created: "}
		}},
		{"stats workspace --days", func(*testing.T) fixture {
			return fixture{args: []string{"stats", f.Workspace, "--days", "30"}, key: f.A.Key, method: http.MethodGet,
				path: "/api/v1/stats", query: "workspace=" + f.Workspace + "&days=30", names: "landings: "}
		}},
		{"rules land", func(t *testing.T) fixture {
			id := f.approvedRule(t)
			return fixture{args: []string{"rules", "land", id}, key: f.A.Key, method: http.MethodPost,
				path: "/api/v1/rules/" + id + "/land", names: "rule " + id + " landed"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checkCommand(t, f.Server, tc.setup) })
	}

	// The plain outputs in full.
	plain := func(args ...string) string {
		t.Helper()
		code, stdout, stderr := run(t, f.URL, f.A.Key, args...)
		if code != 0 {
			t.Fatalf("%v: exit %d\nstdout:\n%s\nstderr:\n%s", args, code, stdout, stderr)
		}
		return stdout
	}
	if got := plain("brief"); !strings.HasPrefix(got, "Finished:\n") || !strings.Contains(got, "\nNeeds you: ") ||
		!strings.Contains(got, "\nSpent: ") || strings.Contains(got, "{") {
		t.Fatalf("brief printed:\n%s", got)
	}
	got := plain("stats")
	for _, line := range []string{"tasks created: ", "tasks finished: ", "items created: ", "items done: ", "items abandoned: ",
		"items reverted: ", "landings: ", "tokens: "} {
		if !strings.Contains(got, "\n"+line) && !strings.HasPrefix(got, line) {
			t.Fatalf("stats has no line %q:\n%s", line, got)
		}
	}
	if !strings.Contains(got, " in, ") || !strings.Contains(got, " out\n") {
		t.Fatalf("stats' tokens line is not '<input> in, <output> out':\n%s", got)
	}
	if !strings.Contains(got, "\na: 150 tokens\n") || !strings.Contains(got, "tokens: 120 in, 30 out\n") {
		t.Fatalf("stats lists no member's tokens:\n%s", got)
	}
	if got := plain("decide", f.decision(t), "approve", "--record", "decision"); !strings.Contains(got, "\nrule ") ||
		!strings.Contains(got, ": docs/decisions/") {
		t.Fatalf("decide --record printed:\n%s", got)
	}
}

func TestBriefCommands_Errors(t *testing.T) {
	f := newBriefFixture(t)
	for _, tc := range []struct {
		args    []string
		message string
	}{
		{[]string{"stats", "--days", "0"}, "days must be 1 to 90"},
		{[]string{"decide", f.decision(t), "approve", "--record", "wiki"}, "record form must be adr, steering or decision"},
	} {
		code, stdout, _ := run(t, f.URL, f.A.Key, tc.args...)
		if code != 1 || !strings.Contains(stdout, tc.message) {
			t.Fatalf("%v: exit %d, stdout\n%s\nwant exit 1 and %q", tc.args, code, stdout, tc.message)
		}
	}
}

func TestStatsCommand_WholeNumbers(t *testing.T) {
	f := newBriefFixture(t)
	if _, err := f.DB().SqlDB.Exec(`INSERT INTO outpost_turn_usage (task_number, turn, user_id, account_id, input_tokens,
		output_tokens, created_at) VALUES (?, 2, ?, 'acct', 1234567, 2000000, ?)`, f.task, f.A.ID,
		time.Now().UTC().Add(-time.Minute).Format("2006-01-02T15:04:05.000Z")); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := run(t, f.URL, f.A.Key, "stats")
	if code != 0 || !strings.Contains(stdout, "tokens: 1234687 in, 2000030 out\n") || !strings.Contains(stdout, "\na: 3234717 tokens\n") {
		t.Fatalf("stats: exit %d\n%s\n%s", code, stdout, stderr)
	}
}

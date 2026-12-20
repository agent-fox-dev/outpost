package events_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// stored is an event as the table holds it.
type stored struct {
	ID          int64
	At          string
	Type        string
	TaskNumber  sql.NullInt64
	WorkspaceID sql.NullString
	OwnerID     string
	Data        map[string]any
}

// after reads every stored event after the id, in id order.
func after(t testing.TB, s *servertest.Server, id int64) []stored {
	t.Helper()
	rows, err := s.DB().SqlDB.Query(
		`SELECT id, at, type, task_number, workspace_id, COALESCE(owner_id, ''), data FROM outpost_events WHERE id > ? ORDER BY id`, id)
	if err != nil {
		t.Fatalf("reading the events: %v", err)
	}
	defer rows.Close()
	var out []stored
	for rows.Next() {
		var e stored
		var data string
		if err := rows.Scan(&e.ID, &e.At, &e.Type, &e.TaskNumber, &e.WorkspaceID, &e.OwnerID, &data); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(data), &e.Data); err != nil {
			t.Fatalf("event %d: data %q: %v", e.ID, data, err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// newest is the highest stored event id, 0 with none.
func newest(t testing.TB, s *servertest.Server) int64 {
	t.Helper()
	var id sql.NullInt64
	if err := s.DB().SqlDB.QueryRow(`SELECT MAX(id) FROM outpost_events`).Scan(&id); err != nil {
		t.Fatalf("reading the newest event: %v", err)
	}
	return id.Int64
}

// types is the types of the events, in order.
func types(evs []stored) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = e.Type
	}
	return out
}

// eventually polls cond every 20 ms until it holds, failing the test with
// what after 20 s.
func eventually(t testing.TB, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("after 20 s: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestMain lowers rapid's checks to 3, unless the command line set them:
// every check of this package's properties runs whole sessions.
func TestMain(m *testing.M) {
	flag.Parse()
	set := false
	flag.Visit(func(f *flag.Flag) { set = set || f.Name == "rapid.checks" })
	if f := flag.Lookup("rapid.checks"); f != nil && !set {
		if cur, err := strconv.Atoi(f.Value.String()); err != nil || cur > 3 {
			_ = f.Value.Set("3")
		}
	}
	os.Exit(m.Run())
}

// publishRaw records an event of the type with the data through Publish
// and Commit, in a transaction of its own.
func publishRaw(t testing.TB, s *servertest.Server, e events.Event) int64 {
	t.Helper()
	var id int64
	err := events.WithTx(context.Background(), s.DB().SqlDB, func(tx *sql.Tx) error {
		var err error
		id, err = events.Publish(context.Background(), tx, e)
		return err
	})
	if err != nil {
		t.Fatalf("publishing %s: %v", e.Type, err)
	}
	return id
}

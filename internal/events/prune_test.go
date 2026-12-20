package events_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// insertAt stores an event of id at the time, as if it had been recorded
// then.
func insertAt(t testing.TB, s *servertest.Server, id int64, at time.Time) {
	t.Helper()
	if _, err := s.DB().SqlDB.Exec(
		`INSERT INTO outpost_events (id, at, type, workspace_id, owner_id, data) VALUES (?, ?, 'workspace.state', 'w', NULL, '{}')`,
		id, at.UTC().Format(audit.TimeLayout)); err != nil {
		t.Fatalf("storing event %d: %v", id, err)
	}
}

// storedIDs is the ids of the stored events.
func storedIDs(t testing.TB, s *servertest.Server) []int64 {
	t.Helper()
	return idsOfStored(after(t, s, 0))
}

func TestPrune_KeepsSevenDays(t *testing.T) {
	ctx := context.Background()
	s := servertest.New(t)
	if got, err := events.PrunedThrough(ctx, s.DB()); err != nil || got != 0 {
		t.Fatalf("a new database's pruned_through: %d %v, want 0", got, err)
	}
	now := time.Now()
	insertAt(t, s, 1, now.Add(-7*24*time.Hour-time.Minute))
	insertAt(t, s, 2, now.Add(-7*24*time.Hour+time.Minute))
	insertAt(t, s, 3, now.Add(-time.Hour))
	prune := func(at time.Time) {
		t.Helper()
		if err := events.Prune(ctx, s.DB(), at); err != nil {
			t.Fatal(err)
		}
	}
	through := func() int64 {
		t.Helper()
		got, err := events.PrunedThrough(ctx, s.DB())
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	prune(now)
	if got := storedIDs(t, s); !slices.Equal(got, []int64{2, 3}) || through() != 1 {
		t.Fatalf("after pruning: ids %v, pruned through %d; want [2 3] and 1", got, through())
	}
	prune(now)
	if through() != 1 {
		t.Errorf("pruning again: pruned through %d, want 1", through())
	}
	prune(now.Add(7 * 24 * time.Hour))
	if got := storedIDs(t, s); len(got) != 0 || through() != 3 {
		t.Errorf("pruning a week later: ids %v, pruned through %d; want none and 3", got, through())
	}

	if events.PruneEvery != time.Hour {
		t.Errorf("events.PruneEvery = %v, want 1h", events.PruneEvery)
	}
	if got := s.Server().EventsPruneEvery(); got != events.PruneEvery {
		t.Errorf("a server without the option prunes every %v, want %v", got, events.PruneEvery)
	}

	// A running server prunes on its own clock.
	fast := servertest.New(t, servertest.WithOptions(func(o *server.Options) { o.EventsPruneEvery = 50 * time.Millisecond }))
	insertAt(t, fast, 100, time.Now().Add(-8*24*time.Hour))
	deadline := time.Now().Add(time.Second)
	for len(storedIDs(t, fast)) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("a server pruning every 50 ms kept an event 8 days old for 1 s")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A start prunes before it serves.
	configDir, dataDir := t.TempDir(), t.TempDir()
	first := servertest.New(t, servertest.WithDirs(configDir, dataDir))
	insertAt(t, first, 7, time.Now().Add(-8*24*time.Hour))
	first.Shutdown()
	second := servertest.New(t, servertest.WithDirs(configDir, dataDir))
	if got := storedIDs(t, second); len(got) != 0 {
		t.Errorf("after a restart: ids %v, want the old event pruned", got)
	}
}

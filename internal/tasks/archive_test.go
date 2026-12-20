package tasks_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

const day = 24 * time.Hour

func TestArchive_StopsAndKeepsTheVolume(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gitWorkspace(t, "web", nil)
	n := f.create(t, f.memberKey, taskBody("web", "sleep 30", nil)).Number
	f.waitState(t, n, "working")
	m := f.sendMessage(t, n, "later", "queue")

	v := f.archived(t, n)
	if v.State != "archived" || v.ArchivedAt == nil {
		t.Fatalf("the archive answered state %q, archived_at %v; want archived with its time", v.State, v.ArchivedAt)
	}
	if _, err := time.Parse(time.RFC3339, *v.ArchivedAt); err != nil {
		t.Fatalf("archived_at %q: %v", *v.ArchivedAt, err)
	}
	cs := f.containersOf(n)
	if len(cs) != 1 || !cs[0].Removed {
		t.Fatalf("the task's containers %+v, want its one container removed", cs)
	}
	eventually(t, "the agent still runs", func() bool { return f.eng.Running() == 0 })
	if f.eng.VolumeDir(containerName(n)) == "" {
		t.Fatal("the archive deleted the task's volume")
	}
	var state string
	if err := f.s.DB().SqlDB.QueryRow(`SELECT state FROM outpost_messages WHERE id = ?`, m.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "cancelled" {
		t.Fatalf("the queued message is %s, want cancelled", state)
	}

	for _, tc := range []struct {
		name string
		r    *servertest.Response
	}{
		{"a second archive", f.archive(t, n)},
		{"a message", f.send(t, n, map[string]any{"text": "x"})},
	} {
		if tc.r.Status != http.StatusConflict || tc.r.ErrorMessage() != "task is archived" {
			t.Errorf("%s: status %d %q, want 409 %q", tc.name, tc.r.Status, tc.r.ErrorMessage(), "task is archived")
		}
	}
	if c := f.countMessages(t, n); c != 1 {
		t.Fatalf("%d messages stored, want only the cancelled one", c)
	}
	if got := f.get(t, f.memberKey, n); got.State != "archived" {
		t.Fatalf("GET answers state %q, want archived", got.State)
	}
	f.transcript(t, f.memberKey, n)
}

func TestArchive_VolumeKeptThirtyDays(t *testing.T) {
	t.Parallel()

	t.Run("the sweep", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.gitWorkspace(t, "web", nil)
		now := time.Now()
		ages := []struct {
			name    string
			age     time.Duration
			deleted bool
		}{
			{"A", 31 * day, true},
			{"B", 30*day + time.Minute, true},
			{"C", 30*day - time.Minute, false},
			{"D", 29 * day, false},
		}
		numbers := map[string]int64{}
		for _, a := range ages {
			n := f.create(t, f.memberKey, taskBody("web", "hi", map[string]any{"title": a.name})).Number
			f.waitState(t, n, "idle")
			f.archived(t, n)
			f.setArchivedAt(t, n, now.Add(-a.age))
			numbers[a.name] = n
		}

		if err := tasks.SweepVolumes(bg(), f.s.DB().SqlDB, f.eng, now); err != nil {
			t.Fatalf("SweepVolumes: %v", err)
		}
		for _, a := range ages {
			n := numbers[a.name]
			gone := f.eng.VolumeDir(containerName(n)) == ""
			v := f.get(t, f.memberKey, n)
			if gone != a.deleted || (v.FilesDeletedAt != nil) != a.deleted {
				t.Errorf("task %s archived %v ago: volume deleted %v, files_deleted_at %v; want deleted %v",
					a.name, a.age, gone, v.FilesDeletedAt, a.deleted)
			}
		}
		if len(f.transcript(t, f.memberKey, numbers["A"])) == 0 {
			t.Fatal("A's transcript is empty after the sweep")
		}

		if tasks.SweepEvery != 24*time.Hour {
			t.Fatalf("tasks.SweepEvery is %v, want 24h", tasks.SweepEvery)
		}
		if got := f.s.SweepEvery(); got != tasks.SweepEvery {
			t.Fatalf("the server sweeps every %v, want %v", got, tasks.SweepEvery)
		}
	})

	t.Run("while the server runs", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, servertest.WithOptions(func(o *server.Options) { o.SweepEvery = 50 * time.Millisecond }))
		if got := f.s.SweepEvery(); got != 50*time.Millisecond {
			t.Fatalf("the server sweeps every %v, want 50ms", got)
		}
		f.gitWorkspace(t, "web", nil)
		n := f.create(t, f.memberKey, taskBody("web", "hi", nil)).Number
		f.waitState(t, n, "idle")
		f.archived(t, n)
		if f.eng.VolumeDir(containerName(n)) == "" {
			t.Fatal("the archive deleted the volume")
		}
		f.setArchivedAt(t, n, time.Now().Add(-31*day))
		deadline := time.Now().Add(time.Second)
		for f.eng.VolumeDir(containerName(n)) != "" {
			if time.Now().After(deadline) {
				t.Fatal("the running server kept the volume of a task archived 31 days ago for a second")
			}
			time.Sleep(10 * time.Millisecond)
		}
		eventually(t, "files_deleted_at is not set", func() bool { return f.get(t, f.memberKey, n).FilesDeletedAt != nil })
	})

	t.Run("at start", func(t *testing.T) {
		t.Parallel()
		local := enginetest.New()
		t.Cleanup(func() { _ = local.Close() })
		local.PathDirs(agenttest.Install(t))
		configDir, dataDir := t.TempDir(), t.TempDir()
		var n int64
		t.Run("an earlier start", func(t *testing.T) {
			f := newFixtureOn(t, local, servertest.WithDirs(configDir, dataDir))
			f.gitWorkspace(t, "web", nil)
			n = f.create(t, f.memberKey, taskBody("web", "hi", nil)).Number
			f.waitState(t, n, "idle")
			f.archived(t, n)
			f.setArchivedAt(t, n, time.Now().Add(-31*day))
		})
		if local.VolumeDir(containerName(n)) == "" {
			t.Fatal("the volume is gone before the second start")
		}
		s := servertest.New(t, servertest.WithDirs(configDir, dataDir), servertest.WithEngine(local))
		if local.VolumeDir(containerName(n)) != "" {
			t.Fatal("the start kept the volume of a task archived 31 days ago")
		}
		var deleted *string
		if err := s.DB().SqlDB.QueryRow(`SELECT files_deleted_at FROM outpost_tasks WHERE number = ?`, n).Scan(&deleted); err != nil {
			t.Fatal(err)
		}
		if deleted == nil {
			t.Fatalf("task %d shows no files_deleted_at after the start", n)
		}
	})
}

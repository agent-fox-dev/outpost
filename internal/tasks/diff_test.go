package tasks_test

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// diffFile is a file of a diff as the API answers it.
type diffFile struct {
	Path      string `json:"path"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

// diffView is a task's diff as the API answers it.
type diffView struct {
	Base       string     `json:"base"`
	MergeBase  string     `json:"merge_base"`
	Files      []diffFile `json:"files"`
	Patch      string     `json:"patch"`
	Truncated  bool       `json:"truncated"`
	SnapshotAt *string    `json:"snapshot_at"`
}

// diff reads task n's diff through the key, failing the test on anything
// but 200.
func (s *shared) diff(t *testing.T, key string, n int64) diffView {
	t.Helper()
	r := s.Do(t, http.MethodGet, taskPath(n, "diff"), key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("task %d's diff: status %d: %s", n, r.Status, r.Body)
	}
	var v diffView
	r.JSON(t, &v)
	return v
}

// containerCount is the number of containers task n was given.
func (s *shared) containerCount(n int64) int {
	count := 0
	for _, c := range s.Local.Containers() {
		if c.Name == tasks.ContainerName(n) {
			count++
		}
	}
	return count
}

// work is what the agent does to the branch: a.go committed, d.go
// deleted and e.go renamed to f.go, b.go changed and c.go left untracked.
const work = "tool printf 'x\\ny\\nz\\n' > a.go && git add a.go && git rm -q d.go && git mv e.go f.go && " +
	"GIT_AUTHOR_NAME=a GIT_AUTHOR_EMAIL=a@example.com GIT_COMMITTER_NAME=a GIT_COMMITTER_EMAIL=a@example.com git commit -q -m work && " +
	"printf 'one\\nTWO\\n' > b.go && echo c > c.go"

func TestDiff(t *testing.T) {
	t.Parallel()
	s := newSleepyShared(t, servertest.WithOptions(func(o *server.Options) { o.MaxAwake = 2 }))
	s.grant(t, s.n, s.C.ID, "watcher")
	s.Repo.Commit(t, "main", map[string]string{
		"b.go": "one\ntwo\n",
		"d.go": "gone\n",
		"e.go": "package e\n\n// E does nothing at all.\nfunc E() {}\n",
	}, "Add the files the work changes")
	branchPoint := s.Repo.Head("main")
	n := s.CreateTask(t, s.A.Key, work)
	s.WaitState(t, n, "idle")
	s.grant(t, n, s.C.ID, "watcher")

	// A task queued behind the awake limit has no diff yet.
	queued := s.CreateTask(t, s.A.Key, "say 1")
	if got := s.State(t, queued); got != "queued" {
		t.Fatalf("the third task is %q, want queued", got)
	}
	if r := s.Do(t, http.MethodGet, taskPath(queued, "diff"), s.A.Key, nil); r.Status != http.StatusConflict || r.ErrorMessage() != "no diff yet" {
		t.Fatalf("the diff of a queued task: status %d: %s", r.Status, r.Body)
	}
	if r := s.Do(t, http.MethodPost, taskPath(queued, "archive"), s.A.Key, nil); r.Status >= 300 {
		t.Fatalf("archiving the queued task: status %d: %s", r.Status, r.Body)
	}

	// main moves on after the branch was made: its change is not the
	// branch's.
	s.Repo.Commit(t, "main", map[string]string{"m.go": "m\n"}, "Move main on")
	want := []diffFile{
		{"a.go", "added", 3, 0},
		{"b.go", "modified", 1, 1},
		{"c.go", "added", 1, 0},
		{"d.go", "deleted", 0, 1},
		{"f.go", "renamed", 0, 0},
	}
	live := s.diff(t, s.C.Key, n)
	switch {
	case live.Base != "main" || live.MergeBase != branchPoint:
		t.Fatalf("the live diff is against %s at %s, want main at the branch point %s", live.Base, live.MergeBase, branchPoint)
	case !slices.Equal(live.Files, want):
		t.Fatalf("the live diff's files are %+v, want %+v", live.Files, want)
	case live.Truncated || live.SnapshotAt != nil:
		t.Fatalf("the live diff is truncated %v with snapshot_at %v", live.Truncated, live.SnapshotAt)
	}
	for _, file := range []string{"+++ b/a.go", "+++ b/b.go", "+++ b/c.go", "+TWO"} {
		if !strings.Contains(live.Patch, file) {
			t.Fatalf("the patch lacks %q:\n%s", file, live.Patch)
		}
	}
	if strings.Contains(live.Patch, "m.go") {
		t.Fatalf("the patch holds main's own change:\n%s", live.Patch)
	}

	// Asleep, the diff is the snapshot of the session's stop, read
	// without starting a container.
	s.putToSleep(t, n)
	sleptAt := s.clock.Now().UTC().Format(audit.TimeLayout)
	containers := s.containerCount(n)
	snap := s.diff(t, s.C.Key, n)
	if !slices.Equal(snap.Files, want) || snap.MergeBase != branchPoint || snap.SnapshotAt == nil || *snap.SnapshotAt != sleptAt {
		t.Fatalf("the asleep task's diff: files %+v at %v, want the files at %s", snap.Files, snap.SnapshotAt, sleptAt)
	}
	if got := s.containerCount(n); got != containers || s.State(t, n) != "asleep" {
		t.Fatalf("reading the snapshot started a container (%d, was %d) or woke the task (%s)", got, containers, s.State(t, n))
	}

	// Awake again, the diff is live.
	s.SendMessage(t, s.A.Key, n, "x", "")
	s.waitEcho(t, n, "x")
	if again := s.diff(t, s.C.Key, n); again.SnapshotAt != nil || !slices.Equal(again.Files, want) {
		t.Fatalf("the diff after the wake: %+v at %v", again.Files, again.SnapshotAt)
	}

	// A patch of 1 MiB is whole; a byte more, and it is cut at 1 MiB.
	big := filepath.Join(s.Local.VolumeDir(tasks.ContainerName(n)), "repo", "big.txt")
	write := func(size int) {
		t.Helper()
		if err := os.WriteFile(big, []byte(strings.Repeat("x", size)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(1000)
	size := 1000 + 1<<20 - len(s.diff(t, s.A.Key, n).Patch)
	write(size)
	if d := s.diff(t, s.A.Key, n); len(d.Patch) != 1<<20 || d.Truncated {
		t.Fatalf("a patch of 1 MiB: %d bytes, truncated %v", len(d.Patch), d.Truncated)
	}
	write(size + 1)
	if d := s.diff(t, s.A.Key, n); len(d.Patch) != 1<<20 || !d.Truncated {
		t.Fatalf("a patch of 1 MiB and a byte: %d bytes, truncated %v", len(d.Patch), d.Truncated)
	}

	// Archived, the diff is the snapshot taken at the archive.
	s.clock.Advance(time.Minute)
	archivedAt := s.clock.Now().UTC().Format(audit.TimeLayout)
	if r := s.Do(t, http.MethodPost, taskPath(n, "archive"), s.A.Key, nil); r.Status >= 300 {
		t.Fatalf("archiving: status %d: %s", r.Status, r.Body)
	}
	if d := s.diff(t, s.C.Key, n); d.SnapshotAt == nil || *d.SnapshotAt != archivedAt || !d.Truncated ||
		!slices.ContainsFunc(d.Files, func(f diffFile) bool { return f.Path == "big.txt" }) {
		t.Fatalf("the archived task's diff: %+v at %v, want the archive's snapshot at %s", d.Files, d.SnapshotAt, archivedAt)
	}
}

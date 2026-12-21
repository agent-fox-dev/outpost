package items_test

import (
	goflag "flag"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/items"
)

// fewChecks lowers rapid's number of checks to n for the test, which must
// not run in parallel: every check starts whole sessions.
func fewChecks(t *testing.T, n int) {
	t.Helper()
	fl := goflag.Lookup("rapid.checks")
	if fl == nil {
		return
	}
	old := fl.Value.String()
	if cur, err := strconv.Atoi(old); err == nil && cur <= n {
		return
	}
	if err := fl.Value.Set(strconv.Itoa(n)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fl.Value.Set(old) })
}

// dependency is how a package an item's package depends on stands on the
// default branch: the files that put it there, and whether speca counts
// it finished.
type dependency struct {
	name     string
	files    func(id string) map[string]string
	finished bool
}

var dependencies = []dependency{
	{"sealed", func(id string) map[string]string { return specPackage(".specs", id, "dep", "sealed", nil, "") }, true},
	{"archived", func(id string) map[string]string { return specPackage(".specs/archive", id, "dep", "active", nil, "") }, true},
	{"every task done or dropped", func(id string) map[string]string {
		return specPackage(".specs", id, "dep", "active", nil, "done", "dropped")
	}, true},
	{"last task done, an earlier one pending", func(id string) map[string]string {
		return specPackage(".specs", id, "dep", "active", nil, "", "done")
	}, false},
	{"a task in progress", func(id string) map[string]string {
		return specPackage(".specs", id, "dep", "active", nil, "done", "in_progress")
	}, false},
	{"last task pending", func(id string) map[string]string {
		return specPackage(".specs", id, "dep", "active", nil, "done", "")
	}, false},
	{"draft", func(id string) map[string]string { return specPackage(".specs", id, "dep", "draft", nil, "") }, false},
	{"missing", func(string) map[string]string { return nil }, false},
}

// probesOf are the dependency probes of item n.
func (f *fixture) probesOf(n int64) []enginetest.ContainerRecord {
	var out []enginetest.ContainerRecord
	for _, c := range f.local.Containers() {
		if strings.HasPrefix(c.Name, "outpost-package-i"+strconv.FormatInt(n, 10)+"-") {
			out = append(out, c)
		}
	}
	return out
}

// countText counts the notices of item n's thread that are want.
func (f *fixture) countText(t *testing.T, n int64, want string) int {
	t.Helper()
	c := 0
	for _, s := range f.threadTexts(t, n) {
		if s == want {
			c++
		}
	}
	return c
}

// The loop starts a ready item exactly when every package its package
// depends on is finished on the default branch, and otherwise keeps it
// ready with one notice naming the first that is not.
func TestStart_Dependencies(t *testing.T) {
	fewChecks(t, 8)
	f := newImplementFixture(t)
	f.wantImplementer(t, 1, implementPrompt(".specs/02_greeting"))
	next := 10
	headMoved := false
	rapid.Check(t, func(rt *rapid.T) {
		drawn := rapid.SliceOfN(rapid.SampledFrom(dependencies), 0, 3).Draw(rt, "dependencies")
		files := map[string]string{}
		var ids []string
		first := ""
		for _, d := range drawn {
			id := strconv.Itoa(next)
			next++
			ids = append(ids, id)
			maps.Copy(files, d.files(id))
			if first == "" && !d.finished {
				first = id
			}
		}
		if len(files) > 0 {
			f.repoW.Commit(t, "main", files, "add the dependencies")
		}
		n := f.readyItem(t, "", ids...)
		probes := 1
		if first == "" {
			eventually(t, 20*time.Second, fmt.Sprintf("item %d is implementing", n), func() bool {
				return f.item(t, n).State == items.StateImplementing
			})
		} else {
			notice := "waiting for package " + first
			eventually(t, 20*time.Second, fmt.Sprintf("item %d notes %q", n, notice), func() bool { return f.countText(t, n, notice) > 0 })
			time.Sleep(300 * time.Millisecond)
			if s := f.item(t, n).State; s != items.StateReady {
				rt.Fatalf("item %d with dependencies %v is %s, want ready", n, ids, s)
			}
			if c := f.countText(t, n, notice); c != 1 {
				rt.Fatalf("item %d notes %q %d times, want once", n, notice, c)
			}
			if len(f.claudeExecs(n)) != 0 {
				rt.Fatalf("item %d ran an agent while waiting", n)
			}
			if !headMoved {
				// A new head of the default branch is checked again, and
				// the same unfinished package is not noted again.
				headMoved, probes = true, 2
				f.repoW.Commit(t, "main", map[string]string{"NOTES.md": "moved " + strconv.FormatInt(n, 10) + "\n"}, "move the head")
				eventually(t, 20*time.Second, "the new head is checked", func() bool {
					probes := f.probesOf(n)
					return len(probes) == 2 && probes[1].Removed
				})
				time.Sleep(200 * time.Millisecond)
				if c := f.countText(t, n, notice); c != 1 || f.item(t, n).State != items.StateReady {
					rt.Fatalf("after the head moved item %d notes %q %d times and is %s, want once and ready", n, notice, c, f.item(t, n).State)
				}
			}
		}
		// The check ran once per head of the default branch, in a probe
		// container that is gone.
		if got := len(f.probesOf(n)); got != probes {
			rt.Fatalf("item %d ran %d dependency probes, want %d", n, got, probes)
		}
		eventually(t, 20*time.Second, "the probes are removed", func() bool {
			for _, c := range f.probesOf(n) {
				if !c.Removed {
					return false
				}
			}
			return true
		})
		if r := f.Do(t, http.MethodPost, "/api/v1/items/"+strconv.FormatInt(n, 10)+"/abandon", f.a.Key, nil); r.Status != http.StatusOK {
			t.Fatalf("abandon: %d %s", r.Status, r.Body)
		}
	})
}

// A dependency probe that fails is not run again on every tick while the
// default branch's head stays where it was.
func TestStart_FailedProbeWaits(t *testing.T) {
	t.Parallel()
	f := newImplementFixture(t)
	f.wantImplementer(t, 1, implementPrompt(".specs/02_greeting"))
	f.local.FailExec("refs/remotes/item/", "the probe failed")
	n := f.readyItem(t, "", "01")
	eventually(t, 20*time.Second, "the probe runs", func() bool { return len(f.probesOf(n)) > 0 })
	time.Sleep(time.Second)
	if got := len(f.probesOf(n)); got != 1 || f.item(t, n).State != items.StateReady {
		t.Fatalf("item %d ran %d dependency probes in a second at a 50 ms tick and is %s, want 1 and ready",
			n, got, f.item(t, n).State)
	}
}

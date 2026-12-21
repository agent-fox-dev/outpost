package items_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/items"
)

// reference is the number reserved after the prefixes and the numbers
// held: one more than the highest, padded to two digits.
func reference(sets ...[]int) string {
	highest := 0
	for _, set := range sets {
		for _, n := range set {
			highest = max(highest, n)
		}
	}
	return fmt.Sprintf("%02d", highest+1)
}

func TestReserve(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	states := []string{items.StateNew, items.StatePlanning, items.StateReady, items.StateDone, items.StateAbandoned}
	rapid.Check(t, func(rt *rapid.T) {
		branch := rapid.SliceOfDistinct(rapid.IntRange(0, 120), rapid.ID[int]).Draw(rt, "branch")
		archive := rapid.SliceOfDistinct(rapid.IntRange(0, 120), rapid.ID[int]).Draw(rt, "archive")
		held := rapid.SliceOfN(rapid.IntRange(1, 120), 0, 5).Draw(rt, "held")
		f.exec(t, `DELETE FROM outpost_items`)
		var holding []int
		for i, number := range held {
			state := rapid.SampledFrom(states).Draw(rt, fmt.Sprintf("state %d", i))
			f.exec(t, `INSERT INTO outpost_items (number, workspace_id, kind, title, text, state, owner_id, package_number, branch,
				created_at, updated_at) VALUES (?, ?, 'feature', 't', 'x', ?, ?, ?, ?, '', '')`,
				i+1, f.wID, state, f.a.ID, fmt.Sprintf("%02d", number), items.Branch(int64(i+1)))
			if state != items.StateDone && state != items.StateAbandoned {
				holding = append(holding, number)
			}
		}
		// Another workspace's items hold no number of this one.
		f.exec(t, `INSERT INTO outpost_items (number, workspace_id, kind, title, text, state, owner_id, package_number, branch,
			created_at, updated_at) VALUES (999, ?, 'feature', 't', 'x', 'planning', ?, '121', 'item-999', '', '')`, f.vID, f.a.ID)
		got, err := items.HeldNumbers(ctx, f.DB().SqlDB, f.wID)
		if err != nil {
			rt.Fatal(err)
		}
		slices.Sort(got)
		slices.Sort(holding)
		if !slices.Equal(got, holding) {
			rt.Fatalf("HeldNumbers = %v, want %v", got, holding)
		}
		if n, want := items.NextNumber(branch, archive, got), reference(branch, archive, holding); n != want {
			rt.Fatalf("NextNumber(%v, %v, %v) = %s, want %s", branch, archive, got, n, want)
		}
	})
	f.exec(t, `DELETE FROM outpost_items`)

	for _, c := range []struct {
		branch []int
		want   string
	}{{nil, "01"}, {[]int{6}, "07"}, {[]int{98}, "99"}, {[]int{99}, "100"}} {
		if got := items.NextNumber(c.branch, nil, nil); got != c.want {
			t.Errorf("NextNumber(%v) = %s, want %s", c.branch, got, c.want)
		}
	}
	// An abandoned item's number is free again.
	f.exec(t, `INSERT INTO outpost_items (number, workspace_id, kind, title, text, state, owner_id, package_number, branch,
		created_at, updated_at) VALUES (1, ?, 'feature', 't', 'x', 'abandoned', ?, '02', 'item-1', '', '')`, f.wID, f.a.ID)
	held, err := items.HeldNumbers(ctx, f.DB().SqlDB, f.wID)
	if err != nil {
		t.Fatal(err)
	}
	if got := items.NextNumber([]int{1}, nil, held); got != "02" {
		t.Errorf("after an abandoned item held 02, the next number is %s, want 02", got)
	}

	lsTree := ".specs/01_a\n.specs/100_x\n.specs/archive\n.specs/prd\n.specs/archive/07_old\n"
	if got := items.ParsePrefixes(lsTree); !slices.Equal(got, []int{1, 100, 7}) {
		t.Errorf("ParsePrefixes = %v, want [1 100 7]", got)
	}
}

func TestReserve_Concurrent(t *testing.T) {
	f := newPlanFixture(t)
	one := f.create(t, f.a.Key, map[string]any{"workspace": "w", "kind": "feature", "title": "One", "text": "Do one"}).Number
	two := f.create(t, f.a.Key, map[string]any{"workspace": "w", "kind": "feature", "title": "Two", "text": "Do two"}).Number
	var a, b string
	eventually(t, 30*time.Second, "both items' packages are recorded", func() bool {
		a, b = f.item(t, one).PackageNumber, f.item(t, two).PackageNumber
		return f.item(t, one).Package != nil && f.item(t, two).Package != nil
	})
	if a == b || !slices.Contains([]string{"02", "03"}, a) || !slices.Contains([]string{"02", "03"}, b) {
		t.Fatalf("the items reserved %s and %s, want 02 and 03", a, b)
	}
	if r := f.Do(t, http.MethodGet, "/api/v1/items/1", f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("GET item 1: %d", r.Status)
	}
}

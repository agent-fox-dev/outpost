package events_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/txsvc/apikit"
	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

func TestVisibility_OwnerAndTeam(t *testing.T) {
	s := servertest.NewSessions(t)
	members := []servertest.Member{s.A, s.B}
	c, k := s.MakeMember(t, "cy")
	cy := servertest.Member{ID: c, Key: k}
	cy.Account = s.ConnectAccount(t, k, "claude-code", "api_key", "cy-key")
	members = append(members, cy)
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		team := members[:rapid.IntRange(2, 3).Draw(rt, "members")]
		var created []int64
		for range rapid.IntRange(1, 4).Draw(rt, "tasks") {
			owner := team[rapid.IntRange(0, len(team)-1).Draw(rt, "owner")]
			created = append(created, s.CreateTask(t, owner.Key, "say 1"))
		}
		for i := range rapid.IntRange(0, 3).Draw(rt, "rechecks") {
			if i%2 == 0 {
				s.TurnWorkspaceRed(t)
			} else {
				s.TurnWorkspaceGreen(t)
			}
		}
		for _, n := range created {
			s.WaitState(t, n, "idle")
		}

		owners := map[int64]string{}
		rows, err := s.DB().SqlDB.Query(`SELECT number, owner_id FROM outpost_tasks`)
		if err != nil {
			rt.Fatal(err)
		}
		for rows.Next() {
			var n int64
			var o string
			if err := rows.Scan(&n, &o); err != nil {
				rt.Fatal(err)
			}
			owners[n] = o
		}
		rows.Close()
		all := after(t, s.Server, 0)
		for _, m := range team {
			var want []int64
			for _, e := range all {
				// A notification is its member's alone.
				if e.Type == events.WorkspaceState || (e.TaskNumber.Valid && owners[e.TaskNumber.Int64] == m.ID) ||
					(strings.HasPrefix(e.Type, "notification.") && e.OwnerID == m.ID) {
					want = append(want, e.ID)
				}
			}
			got, err := events.Visible(ctx, s.DB(), m.ID, 0, 10000)
			if err != nil {
				rt.Fatal(err)
			}
			if ids := idsOf(got); !slices.Equal(ids, want) {
				rt.Fatalf("member %s sees %v, want %v", m.ID, ids, want)
			}
		}

		// A rule replaced for the prefix shows every task to every member,
		// and the rule it replaced restores the owner's.
		prev := events.RegisterVisibility("task.", func(context.Context, *apikit.DB, string, events.Event) bool { return true })
		got, err := events.Visible(ctx, s.DB(), team[0].ID, 0, 10000)
		events.RegisterVisibility("task.", prev)
		if err != nil {
			rt.Fatal(err)
		}
		// Other members' notifications stay theirs.
		var shown []stored
		for _, e := range all {
			if !strings.HasPrefix(e.Type, "notification.") || e.OwnerID == team[0].ID {
				shown = append(shown, e)
			}
		}
		if ids, want := idsOf(got), idsOfStored(shown); !slices.Equal(ids, want) {
			rt.Fatalf("with every task shown: %v, want %v", ids, want)
		}
	})

	// An event of a type no rule's prefix matches is visible to nobody.
	id := publishRaw(t, s.Server, events.Workspace("other.thing", s.WorkspaceID(t), map[string]any{}))
	for _, m := range members {
		got, err := events.Visible(ctx, s.DB(), m.ID, id-1, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Errorf("member %s sees %v of an unregistered type", m.ID, idsOf(got))
		}
	}
	if n := newest(t, s.Server); n != id {
		t.Fatalf("the unregistered event is %d, the newest %d", id, n)
	}
}

func idsOf(evs []events.Event) []int64 {
	var out []int64
	for _, e := range evs {
		out = append(out, e.ID)
	}
	return out
}

func idsOfStored(evs []stored) []int64 {
	var out []int64
	for _, e := range evs {
		out = append(out, e.ID)
	}
	return out
}

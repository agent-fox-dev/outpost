package secrets_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/google/uuid"
	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/secrets"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

func TestForSession_OwnerAndTeamOnly(t *testing.T) {
	s := servertest.New(t)
	db := s.DB().SqlDB
	v := s.Vault()
	ctx := context.Background()
	// Few names, so that members' and the team's secrets collide.
	pool := []string{"GH_TOKEN", "NPM_TOKEN", "AWS_KEY", "A", "B", "C"}
	var seq int

	insert := func(rt *rapid.T, scope, owner, name string) string {
		seq++
		value := fmt.Sprintf("value-%d-%s-%s", seq, scope, name)
		sealed, err := v.Seal([]byte(value))
		if err != nil {
			rt.Fatal(err)
		}
		if _, err := db.Exec(
			`INSERT INTO outpost_secrets (id, scope, owner_id, name, sealed, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
			uuid.NewString(), scope, owner, name, sealed, "2026-01-01T00:00:00.000Z",
		); err != nil {
			rt.Fatal(err)
		}
		return value
	}
	distinctNames := func(rt *rapid.T, label string) []string {
		return rapid.SliceOfNDistinct(rapid.SampledFrom(pool), 0, 5, rapid.ID[string]).Draw(rt, label)
	}

	rapid.Check(t, func(rt *rapid.T) {
		if _, err := db.Exec(`DELETE FROM outpost_secrets`); err != nil {
			rt.Fatal(err)
		}
		n := rapid.IntRange(2, 4).Draw(rt, "members")
		members := make([]string, n)
		personal := make(map[string]map[string]string, n)
		for i := range members {
			members[i] = fmt.Sprintf("member-%d", i)
			personal[members[i]] = map[string]string{}
		}
		team := map[string]string{}
		for _, name := range distinctNames(rt, "team secrets") {
			team[name] = insert(rt, "team", "", name)
		}
		for _, m := range members {
			for _, name := range distinctNames(rt, "secrets of "+m) {
				personal[m][name] = insert(rt, "member", m, name)
			}
		}

		for _, m := range members {
			got, err := secrets.ForSession(ctx, db, v, m, "")
			if err != nil {
				rt.Fatalf("ForSession(%s): %v", m, err)
			}
			want := maps.Clone(team)
			maps.Copy(want, personal[m])
			if gotNames, wantNames := slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)); !slices.Equal(gotNames, wantNames) {
				rt.Fatalf("ForSession(%s) gives %v, want its own and the team's names %v", m, gotNames, wantNames)
			}
			for name, value := range want {
				if got[name] != value {
					rt.Fatalf("ForSession(%s)[%s] = %q, want %q", m, name, got[name], value)
				}
			}
			for _, other := range members {
				if other == m {
					continue
				}
				for name, value := range personal[other] {
					for gotName, gotValue := range got {
						if gotValue == value && want[gotName] != value {
							rt.Fatalf("ForSession(%s)[%s] holds %s's personal %s", m, gotName, other, name)
						}
					}
				}
			}
		}
	})
}

func TestForSession_WorkspaceScopes(t *testing.T) {
	s := servertest.New(t)
	db := s.DB().SqlDB
	v := s.Vault()
	ctx := context.Background()
	pool := []string{"GH_TOKEN", "NPM_TOKEN", "AWS_KEY", "A", "B"}
	var seq int

	insert := func(rt *rapid.T, scope, owner, name string, workspaces []string) string {
		seq++
		value := fmt.Sprintf("value-%d-%s-%s", seq, scope, name)
		sealed, err := v.Seal([]byte(value))
		if err != nil {
			rt.Fatal(err)
		}
		list, err := json.Marshal(workspaces)
		if err != nil {
			rt.Fatal(err)
		}
		if _, err := db.Exec(
			`INSERT INTO outpost_secrets (id, scope, owner_id, name, sealed, updated_at, workspaces) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			uuid.NewString(), scope, owner, name, sealed, "2026-01-01T00:00:00.000Z", string(list),
		); err != nil {
			rt.Fatal(err)
		}
		return value
	}

	rapid.Check(t, func(rt *rapid.T) {
		if _, err := db.Exec(`DELETE FROM outpost_secrets`); err != nil {
			rt.Fatal(err)
		}
		workspaces := make([]string, rapid.IntRange(1, 3).Draw(rt, "workspaces"))
		for i := range workspaces {
			workspaces[i] = uuid.NewString()
		}
		// A team secret's workspaces: a subset of the workspaces, possibly
		// none, meaning every workspace.
		type teamSecret struct {
			value      string
			workspaces []string
		}
		team := map[string]teamSecret{}
		for _, name := range rapid.SliceOfNDistinct(rapid.SampledFrom(pool), 0, len(pool), rapid.ID[string]).Draw(rt, "team secrets") {
			scoped := rapid.SliceOfNDistinct(rapid.SampledFrom(workspaces), 0, len(workspaces), rapid.ID[string]).Draw(rt, "workspaces of "+name)
			if scoped == nil {
				scoped = []string{}
			}
			team[name] = teamSecret{insert(rt, "team", "", name, scoped), scoped}
		}
		owners := []string{"member-0", "member-1"}
		personal := map[string]map[string]string{}
		for _, m := range owners {
			personal[m] = map[string]string{}
			for _, name := range rapid.SliceOfNDistinct(rapid.SampledFrom(pool), 0, 3, rapid.ID[string]).Draw(rt, "secrets of "+m) {
				personal[m][name] = insert(rt, "member", m, name, []string{})
			}
		}

		// "" is a session in no workspace: only the unscoped team secrets.
		for _, m := range owners {
			for _, w := range append([]string{""}, workspaces...) {
				got, err := secrets.ForSession(ctx, db, v, m, w)
				if err != nil {
					rt.Fatalf("ForSession(%s, %q): %v", m, w, err)
				}
				want := map[string]string{}
				for name, sec := range team {
					if len(sec.workspaces) == 0 || slices.Contains(sec.workspaces, w) {
						want[name] = sec.value
					}
				}
				maps.Copy(want, personal[m])
				if !maps.Equal(got, want) {
					rt.Fatalf("ForSession(%s, %q) gives %v, want %v", m, w, got, want)
				}
			}
		}
	})
}

func TestForSessionSources_TheValueGivenAndItsScope(t *testing.T) {
	s := servertest.New(t)
	db := s.DB().SqlDB
	v := s.Vault()
	insert := func(scope, owner, name, value string, workspaces []string) {
		sealed, err := v.Seal([]byte(value))
		if err != nil {
			t.Fatal(err)
		}
		list, _ := json.Marshal(workspaces)
		if _, err := db.Exec(
			`INSERT INTO outpost_secrets (id, scope, owner_id, name, sealed, updated_at, workspaces) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			uuid.NewString(), scope, owner, name, sealed, "2026-01-01T00:00:00.000Z", string(list),
		); err != nil {
			t.Fatal(err)
		}
	}
	insert("team", "", "GH_TOKEN", "team-gh", []string{})
	insert("team", "", "NPM_TOKEN", "team-npm", []string{})
	insert("team", "", "ELSEWHERE", "team-elsewhere", []string{"ws-2"})
	insert("member", "m1", "GH_TOKEN", "own-gh", []string{})
	insert("member", "m1", "OWN", "own", []string{})
	insert("member", "m2", "THEIRS", "theirs", []string{})

	got, err := secrets.ForSessionSources(context.Background(), db, v, "m1", "ws-1")
	if err != nil {
		t.Fatal(err)
	}
	want := []secrets.SessionSecret{
		{Name: "GH_TOKEN", Value: "own-gh", Scope: secrets.ScopeMember},
		{Name: "NPM_TOKEN", Value: "team-npm", Scope: secrets.ScopeTeam},
		{Name: "OWN", Value: "own", Scope: secrets.ScopeMember},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ForSessionSources = %+v, want %+v", got, want)
	}
	values, err := secrets.ForSession(context.Background(), db, v, "m1", "ws-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, sec := range got {
		if values[sec.Name] != sec.Value {
			t.Errorf("ForSession gives %s %q, ForSessionSources %q", sec.Name, values[sec.Name], sec.Value)
		}
	}
	if len(values) != len(got) {
		t.Errorf("ForSession gives %d secrets, ForSessionSources %d", len(values), len(got))
	}
}

package secrets_test

import (
	"context"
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
			got, err := secrets.ForSession(ctx, db, v, m)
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

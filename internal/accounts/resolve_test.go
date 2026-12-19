package accounts_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/accounts"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// stored is one row of the model: a member's account (owner set) or a team
// key (owner empty), in the order it was inserted.
type stored struct {
	id, owner, agent, kind string
}

// choose is the model of the rule: the member's own account for the agent,
// a subscription before an API key and within a kind the one stored last;
// else the team's key for the agent stored first; else none.
func choose(rows []stored, member, agent string) (stored, bool) {
	for _, kind := range []string{"subscription", "api_key"} {
		for i := len(rows) - 1; i >= 0; i-- {
			if r := rows[i]; r.owner == member && r.agent == agent && r.kind == kind {
				return r, true
			}
		}
	}
	for _, r := range rows {
		if r.owner == "" && r.agent == agent {
			return r, true
		}
	}
	return stored{}, false
}

func TestResolve_ChoosesOwnThenTeamNeverOthers(t *testing.T) {
	s := servertest.New(t)
	db := s.DB().SqlDB
	ctx := context.Background()
	agents := []string{"claude-code", "codex"}
	var seq int

	rapid.Check(t, func(rt *rapid.T) {
		if _, err := db.Exec(`DELETE FROM outpost_agent_accounts`); err != nil {
			rt.Fatal(err)
		}
		n := rapid.IntRange(2, 4).Draw(rt, "members")
		members := make([]string, n)
		for i := range members {
			members[i] = fmt.Sprintf("member-%d", i)
		}
		inserts := rapid.IntRange(0, 12).Draw(rt, "inserts")
		var rows []stored
		for i := range inserts {
			seq++
			r := stored{id: fmt.Sprintf("row-%d", seq), agent: rapid.SampledFrom(agents).Draw(rt, fmt.Sprintf("agent %d", i))}
			if rapid.Bool().Draw(rt, fmt.Sprintf("team %d", i)) {
				r.kind = "api_key"
			} else {
				r.owner = rapid.SampledFrom(members).Draw(rt, fmt.Sprintf("owner %d", i))
				r.kind = rapid.SampledFrom([]string{"subscription", "api_key"}).Draw(rt, fmt.Sprintf("kind %d", i))
			}
			// Every row carries the same timestamp: the order of insertion
			// alone decides between rows.
			if _, err := db.Exec(
				`INSERT INTO outpost_agent_accounts (id, owner_id, agent, kind, name, sealed, created_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?)`,
				r.id, r.owner, r.agent, r.kind, "n-"+r.id, []byte("sealed"), "2026-01-01T00:00:00.000Z",
			); err != nil {
				rt.Fatal(err)
			}
			rows = append(rows, r)
		}

		for _, m := range members {
			for _, a := range agents {
				got, err := accounts.Resolve(ctx, db, m, a)
				want, ok := choose(rows, m, a)
				if !ok {
					if !errors.Is(err, accounts.ErrNoAccount) {
						rt.Fatalf("Resolve(%s, %s) = %+v, %v; want ErrNoAccount", m, a, got, err)
					}
					if msg := "connect an account for " + a; err.Error() != msg {
						rt.Fatalf("Resolve(%s, %s) error %q, want %q", m, a, err, msg)
					}
					continue
				}
				if err != nil {
					rt.Fatalf("Resolve(%s, %s): %v; want %s", m, a, err, want.id)
				}
				if got.ID != want.id {
					rt.Fatalf("Resolve(%s, %s) chose %s, want %s", m, a, got.ID, want.id)
				}
				if got.OwnerID != m && !got.Team {
					rt.Fatalf("Resolve(%s, %s) chose %s, owned by %q and not a team key", m, a, got.ID, got.OwnerID)
				}
				if got.Team != (want.owner == "") || got.Agent != a || got.Kind != want.kind {
					rt.Fatalf("Resolve(%s, %s) = %+v, want team %v, agent %s, kind %s", m, a, got, want.owner == "", a, want.kind)
				}
			}
		}
	})
}

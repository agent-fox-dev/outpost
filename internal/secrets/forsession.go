package secrets

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/agent-fox-dev/outpost/internal/vault"
)

// ForSession returns the secrets a session of the member in the workspace
// workspaceID receives, by name: every team secret whose workspaces list is
// empty or holds workspaceID, then the member's personal secrets over them,
// so that a personal value wins over a team secret of the same name. With
// workspaceID "", a session in no workspace, only the team secrets of
// every workspace are given. No other member's personal secret is read.
func ForSession(ctx context.Context, db *sql.DB, v *vault.Vault, ownerID, workspaceID string) (map[string]string, error) {
	given, err := ForSessionSources(ctx, db, v, ownerID, workspaceID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(given))
	for _, s := range given {
		out[s.Name] = s.Value
	}
	return out, nil
}

// SessionSecret is a secret a session receives: its name, its value and
// the scope of the secret the value is, ScopeMember or ScopeTeam.
type SessionSecret struct {
	Name  string
	Value string
	Scope string
}

// ForSessionSources returns the secrets ForSession gives, ordered by name,
// each with the scope of the secret whose value the session receives: a
// personal secret that shadows a team secret of its name is the one given,
// and the team secret is not.
func ForSessionSources(ctx context.Context, db *sql.DB, v *vault.Vault, ownerID, workspaceID string) ([]SessionSecret, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT scope, name, sealed, workspaces FROM outpost_secrets
		  WHERE scope = ? OR (scope = ? AND owner_id = ?)`,
		ScopeTeam, ScopeMember, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	given := map[string]SessionSecret{}
	for rows.Next() {
		var scope, name, list string
		var sealed []byte
		if err := rows.Scan(&scope, &name, &sealed, &list); err != nil {
			return nil, err
		}
		if scope == ScopeTeam {
			if _, own := given[name]; own && given[name].Scope == ScopeMember {
				continue
			}
			var scoped []string
			if err := json.Unmarshal([]byte(list), &scoped); err != nil {
				return nil, fmt.Errorf("reading the workspaces of the team secret %s: %w", name, err)
			}
			if len(scoped) > 0 && !slices.Contains(scoped, workspaceID) {
				continue
			}
		}
		value, err := v.Open(sealed)
		if err != nil {
			return nil, fmt.Errorf("opening the %s secret %s: %w", scope, name, err)
		}
		given[name] = SessionSecret{Name: name, Value: string(value), Scope: scope}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]SessionSecret, 0, len(given))
	for _, s := range given {
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b SessionSecret) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

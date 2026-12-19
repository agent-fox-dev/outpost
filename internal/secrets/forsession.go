package secrets

import (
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
	rows, err := db.QueryContext(ctx,
		`SELECT scope, name, sealed, workspaces FROM outpost_secrets
		  WHERE scope = ? OR (scope = ? AND owner_id = ?)`,
		ScopeTeam, ScopeMember, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	teamValues, own := map[string]string{}, map[string]string{}
	for rows.Next() {
		var scope, name, list string
		var sealed []byte
		if err := rows.Scan(&scope, &name, &sealed, &list); err != nil {
			return nil, err
		}
		if scope == ScopeTeam {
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
		if scope == ScopeTeam {
			teamValues[name] = string(value)
		} else {
			own[name] = string(value)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for name, value := range own {
		teamValues[name] = value
	}
	return teamValues, nil
}

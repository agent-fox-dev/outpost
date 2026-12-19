// Package store keeps Outpost's own tables in apikit's SQLite database.
package store

import (
	"context"
	"database/sql"
	"fmt"
)

// schema holds Outpost's tables, created when missing. They live beside
// apikit's tables and may reference them.
var schema = []string{
	// outpost_team records the apikit organization that is the team. It
	// holds at most one row.
	`CREATE TABLE IF NOT EXISTS outpost_team (
	id INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
	org_id TEXT NOT NULL REFERENCES orgs(id)
)`,
}

// Migrate creates every Outpost table that does not exist yet.
func Migrate(ctx context.Context, db *sql.DB) error {
	for _, stmt := range schema {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("creating Outpost's tables: %w", err)
		}
	}
	return nil
}

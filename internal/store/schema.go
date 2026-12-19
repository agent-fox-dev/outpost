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
	// holds at most one row. bootstrap_admin_id is the user whose sign-in
	// with the bootstrap admin email made them the team's first Admin.
	`CREATE TABLE IF NOT EXISTS outpost_team (
	id INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
	org_id TEXT NOT NULL REFERENCES orgs(id),
	bootstrap_admin_id TEXT
)`,
	// outpost_invites holds the team's invites. Only the hash of an invite's
	// token is kept: token_hash is its lowercase hex SHA-256. created_by is
	// NULL when the admin token created the invite.
	`CREATE TABLE IF NOT EXISTS outpost_invites (
	id TEXT NOT NULL PRIMARY KEY,
	role TEXT NOT NULL CHECK (role IN ('member', 'admin')),
	token_hash TEXT NOT NULL UNIQUE,
	expires_at TEXT NOT NULL,
	created_by TEXT REFERENCES users(id) ON DELETE SET NULL,
	revoked_at TEXT,
	used_at TEXT,
	used_by TEXT REFERENCES users(id) ON DELETE SET NULL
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

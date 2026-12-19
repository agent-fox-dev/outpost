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
	// outpost_agent_accounts holds members' agent accounts and the team's
	// API keys. owner_id is the owning user's id, or '' for a team key; it
	// is never NULL. sealed is the credential sealed by the vault, never the
	// credential itself. id is a UUID v4; created_at is RFC 3339 UTC with
	// milliseconds, and ties in time are broken by rowid, so rows order as
	// they were inserted. created_by is NULL when the admin token added the
	// row.
	`CREATE TABLE IF NOT EXISTS outpost_agent_accounts (
	id TEXT NOT NULL PRIMARY KEY,
	owner_id TEXT NOT NULL,
	agent TEXT NOT NULL CHECK (agent IN ('claude-code', 'codex')),
	kind TEXT NOT NULL CHECK (kind IN ('subscription', 'api_key')),
	name TEXT NOT NULL,
	sealed BLOB NOT NULL,
	created_at TEXT NOT NULL,
	created_by TEXT REFERENCES users(id) ON DELETE SET NULL
)`,
	// outpost_secrets holds members' personal secrets (scope 'member',
	// owner_id the member's user id) and the team's secrets (scope 'team',
	// owner_id ''). owner_id is never NULL, so the unique key holds for team
	// rows too. sealed is the value sealed by the vault, never the value
	// itself. id is a UUID v4; updated_at is RFC 3339 UTC with milliseconds.
	// updated_by is NULL when the admin token wrote the row.
	`CREATE TABLE IF NOT EXISTS outpost_secrets (
	id TEXT NOT NULL PRIMARY KEY,
	scope TEXT NOT NULL CHECK (scope IN ('member', 'team')),
	owner_id TEXT NOT NULL,
	name TEXT NOT NULL,
	sealed BLOB NOT NULL,
	updated_at TEXT NOT NULL,
	updated_by TEXT REFERENCES users(id) ON DELETE SET NULL,
	UNIQUE (scope, owner_id, name)
)`,
	// outpost_audit is the audit log: one row per change to the team's
	// access, keys and secrets, written in the change's own transaction.
	// AUTOINCREMENT never reuses an id, so ids order the entries as they
	// were written. at is RFC 3339 UTC with milliseconds. actor_kind is
	// 'member' or 'admin_token'; actor_id is the member's user id, '' for
	// the admin token. details is a JSON object that never holds a secret
	// or credential value.
	`CREATE TABLE IF NOT EXISTS outpost_audit (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	at TEXT NOT NULL,
	actor_kind TEXT NOT NULL,
	actor_id TEXT NOT NULL,
	action TEXT NOT NULL,
	subject_kind TEXT NOT NULL,
	subject_id TEXT NOT NULL,
	details TEXT NOT NULL
)`,
	// The pruner removes entries by their time.
	`CREATE INDEX IF NOT EXISTS outpost_audit_at ON outpost_audit (at)`,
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

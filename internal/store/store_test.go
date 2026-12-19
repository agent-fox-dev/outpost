package store_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/store"
)

// releasedSecrets is outpost_secrets as released databases hold it, before
// team secrets could be limited to workspaces.
const releasedSecrets = `CREATE TABLE outpost_secrets (
	id TEXT NOT NULL PRIMARY KEY,
	scope TEXT NOT NULL CHECK (scope IN ('member', 'team')),
	owner_id TEXT NOT NULL,
	name TEXT NOT NULL,
	sealed BLOB NOT NULL,
	updated_at TEXT NOT NULL,
	updated_by TEXT REFERENCES users(id) ON DELETE SET NULL,
	UNIQUE (scope, owner_id, name)
)`

// openDatabase opens a new apikit database in a temporary directory.
func openDatabase(t *testing.T) *apikit.DB {
	t.Helper()
	db, err := apikit.OpenDatabase(filepath.Join(t.TempDir(), "apikit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.SqlDB.Close() })
	return db
}

// columnsOf names the columns of the table.
func columnsOf(t *testing.T, db *apikit.DB, table string) []string {
	t.Helper()
	rows, err := db.SqlDB.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		out = append(out, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMigrate_AddsTheWorkspacesOfTeamSecretsToAReleasedDatabase(t *testing.T) {
	ctx := context.Background()
	db := openDatabase(t)
	if _, err := db.SqlDB.Exec(releasedSecrets); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SqlDB.Exec(`INSERT INTO outpost_secrets (id, scope, owner_id, name, sealed, updated_at)
		VALUES ('s1', 'team', '', 'GH_TOKEN', x'00', '2026-01-01T00:00:00.000Z')`); err != nil {
		t.Fatal(err)
	}

	// Twice: the second start finds the column there.
	for range 2 {
		if err := store.Migrate(ctx, db.SqlDB); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
	}
	if cols := columnsOf(t, db, "outpost_secrets"); !slices.Contains(cols, "workspaces") {
		t.Fatalf("outpost_secrets has the columns %v, want workspaces among them", cols)
	}
	var workspaces string
	if err := db.SqlDB.QueryRow(`SELECT workspaces FROM outpost_secrets WHERE id = 's1'`).Scan(&workspaces); err != nil {
		t.Fatal(err)
	}
	if workspaces != "[]" {
		t.Fatalf("the released secret's workspaces %q, want []: every workspace's", workspaces)
	}
}

func TestMigrate_NewDatabase(t *testing.T) {
	db := openDatabase(t)
	if err := store.Migrate(context.Background(), db.SqlDB); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if cols := columnsOf(t, db, "outpost_secrets"); !slices.Contains(cols, "workspaces") {
		t.Fatalf("outpost_secrets has the columns %v, want workspaces among them", cols)
	}
}

func TestAddColumn_OnlyWhenMissing(t *testing.T) {
	ctx := context.Background()
	db := openDatabase(t)
	if _, err := db.SqlDB.Exec(`CREATE TABLE things (id TEXT NOT NULL PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SqlDB.Exec(`INSERT INTO things (id) VALUES ('a')`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := store.AddColumn(ctx, db.SqlDB, "things", "size", "INTEGER NOT NULL DEFAULT 7"); err != nil {
			t.Fatalf("AddColumn: %v", err)
		}
	}
	if cols := columnsOf(t, db, "things"); !slices.Equal(cols, []string{"id", "size"}) {
		t.Fatalf("things has the columns %v, want [id size]", cols)
	}
	var size int
	if err := db.SqlDB.QueryRow(`SELECT size FROM things WHERE id = 'a'`).Scan(&size); err != nil {
		t.Fatal(err)
	}
	if size != 7 {
		t.Fatalf("the existing row's size %d, want the default 7", size)
	}
	if err := store.AddColumn(ctx, db.SqlDB, "missing", "size", "INTEGER"); err == nil {
		t.Fatal("AddColumn on a table that does not exist answered no error")
	}
}

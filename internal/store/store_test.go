package store_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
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

// releasedTranscript is outpost_transcript as databases held it before
// guard events.
const releasedTranscript = `CREATE TABLE outpost_transcript (
	task_id TEXT NOT NULL REFERENCES outpost_tasks(id) ON DELETE CASCADE,
	seq INTEGER NOT NULL,
	at TEXT NOT NULL,
	kind TEXT NOT NULL CHECK (kind IN ('user', 'agent', 'tool', 'result', 'script', 'notice')),
	author TEXT,
	data TEXT NOT NULL,
	PRIMARY KEY (task_id, seq)
)`

func TestMigrate_TranscriptTakesGuardEvents(t *testing.T) {
	ctx := context.Background()
	db := openDatabase(t)
	if err := store.Migrate(ctx, db.SqlDB); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	for _, stmt := range []string{
		`DROP TABLE outpost_transcript`,
		releasedTranscript,
		`INSERT INTO outpost_workspaces (id, name, hub, repo, hub_url, credential_user, default_branch, health_command, health_timeout_s,
			image, items_allowed, items_reason, weak_policy, state, state_reason, created_at)
			VALUES ('w1', 'app', 'git', 'r', '', '', 'main', 'true', 60, 'i', 1, '', 0, 'green', '', '2026-01-01T00:00:00.000Z')`,
		`INSERT INTO outpost_tasks (id, number, title, workspace_id, base_branch, branch, agent, model, prompt, owner_id, account_id, state, created_at)
			VALUES ('t1', 1, 't', 'w1', 'main', 'outpost/1', 'claude-code', 'm', 'p', 'u', 'a', 'idle', '2026-01-01T00:00:00.000Z')`,
		`INSERT INTO outpost_transcript (task_id, seq, at, kind, data) VALUES ('t1', 1, '2026-01-01T00:00:00.000Z', 'notice', '{"text":"kept"}')`,
	} {
		if _, err := db.SqlDB.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for range 2 {
		if err := store.Migrate(ctx, db.SqlDB); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
	}
	if _, err := db.SqlDB.Exec(`INSERT INTO outpost_transcript (task_id, seq, at, kind, data) VALUES ('t1', 2, '2026-01-01T00:00:01.000Z', 'guard', '{}')`); err != nil {
		t.Fatalf("a guard event: %v", err)
	}
	if _, err := db.SqlDB.Exec(`INSERT INTO outpost_transcript (task_id, seq, at, kind, data) VALUES ('t1', 3, '2026-01-01T00:00:02.000Z', 'turn', '{}')`); err != nil {
		t.Fatalf("a turn event: %v", err)
	}
	var data string
	if err := db.SqlDB.QueryRow(`SELECT data FROM outpost_transcript WHERE task_id = 't1' AND seq = 1`).Scan(&data); err != nil || data != `{"text":"kept"}` {
		t.Fatalf("the event before the migration: %v %q", err, data)
	}
}

// releasedWorkspaces is outpost_workspaces as databases held it before
// GitLab hubs, before the columns added later.
const releasedWorkspaces = `CREATE TABLE outpost_workspaces (
	id TEXT NOT NULL PRIMARY KEY,
	name TEXT NOT NULL UNIQUE,
	hub TEXT NOT NULL CHECK (hub IN ('parley', 'github', 'git')),
	repo TEXT NOT NULL,
	hub_url TEXT NOT NULL,
	credential_user TEXT NOT NULL,
	default_branch TEXT NOT NULL,
	health_command TEXT NOT NULL,
	health_timeout_s INTEGER NOT NULL,
	image TEXT NOT NULL,
	credential BLOB,
	items_allowed INTEGER NOT NULL,
	items_reason TEXT NOT NULL,
	weak_policy INTEGER NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('green', 'red', 'held')),
	state_reason TEXT NOT NULL,
	models TEXT NOT NULL DEFAULT '{}',
	paused INTEGER NOT NULL DEFAULT 0,
	hub_rules TEXT NOT NULL DEFAULT '[]',
	created_at TEXT NOT NULL,
	created_by TEXT REFERENCES users(id) ON DELETE SET NULL
)`

func TestMigrate_WorkspacesTakeGitLab(t *testing.T) {
	ctx := context.Background()
	db := openDatabase(t)
	if err := store.Migrate(ctx, db.SqlDB); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	// The released table, holding a workspace that a protected path (whose
	// reference cascades) and a task (whose reference does not) name.
	for _, stmt := range []string{
		`DROP TABLE outpost_workspaces`,
		releasedWorkspaces,
		`INSERT INTO outpost_workspaces (id, name, hub, repo, hub_url, credential_user, default_branch, health_command, health_timeout_s,
			image, items_allowed, items_reason, weak_policy, state, state_reason, created_at)
			VALUES ('w1', 'app', 'git', 'r', '', '', 'main', 'true', 60, 'i', 1, '', 0, 'green', '', '2026-01-01T00:00:00.000Z')`,
		`INSERT INTO outpost_protected_paths (id, workspace_id, glob, approver_id, block, created_at)
			VALUES ('p1', 'w1', 'docs/**', NULL, 1, '2026-01-01T00:00:00.000Z')`,
		`INSERT INTO outpost_tasks (id, number, title, workspace_id, base_branch, branch, agent, model, prompt, owner_id, account_id,
			state, created_at) VALUES ('t1', 1, 't', 'w1', 'main', 'outpost/1', 'claude-code', 'm', 'p', 'u', 'a', 'idle',
			'2026-01-01T00:00:00.000Z')`,
	} {
		if _, err := db.SqlDB.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for range 2 {
		if err := store.Migrate(ctx, db.SqlDB); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
	}
	if _, err := db.SqlDB.Exec(`INSERT INTO outpost_workspaces (id, name, hub, repo, hub_url, credential_user, default_branch, health_command,
		health_timeout_s, image, items_allowed, items_reason, weak_policy, state, state_reason, created_at, allowed_hosts)
		VALUES ('w2', 'lab', 'gitlab', 'grp/app', 'https://gitlab.com/api/v4', '', 'main', 'true', 60, 'i', 0, '', 0, 'green', '',
		'2026-01-01T00:00:00.000Z', '["x"]')`); err != nil {
		t.Fatalf("a GitLab workspace: %v", err)
	}
	if _, err := db.SqlDB.Exec(`UPDATE outpost_workspaces SET hub = 'svn' WHERE id = 'w2'`); err == nil {
		t.Fatal("the widened check took the hub svn")
	}
	var name, hosts string
	if err := db.SqlDB.QueryRow(`SELECT name, allowed_hosts FROM outpost_workspaces WHERE id = 'w1'`).Scan(&name, &hosts); err != nil ||
		name != "app" || hosts != "[]" {
		t.Fatalf("the workspace before the migration: %v %q %q", err, name, hosts)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM outpost_protected_paths WHERE id = 'p1' AND workspace_id = 'w1'`,
		`SELECT COUNT(*) FROM outpost_tasks WHERE id = 't1' AND workspace_id = 'w1'`,
	} {
		var n int
		if err := db.SqlDB.QueryRow(q).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s: %d (%v), want the row kept", q, n, err)
		}
	}
	if _, err := db.SqlDB.Exec(`INSERT INTO outpost_tasks (id, number, title, workspace_id, base_branch, branch, agent, model, prompt,
		owner_id, account_id, state, created_at) VALUES ('t2', 2, 't', 'nope', 'main', 'outpost/2', 'claude-code', 'm', 'p', 'u', 'a',
		'idle', '2026-01-01T00:00:00.000Z')`); err == nil {
		t.Fatal("a task of no workspace was stored: foreign keys are off after the migration")
	}
}

func TestMigrate_GivesOlderTasksAProxySecret(t *testing.T) {
	ctx := context.Background()
	db := openDatabase(t)
	if err := store.Migrate(ctx, db.SqlDB); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO outpost_workspaces (id, name, hub, repo, hub_url, credential_user, default_branch, health_command, health_timeout_s,
			image, items_allowed, items_reason, weak_policy, state, state_reason, created_at)
			VALUES ('w1', 'app', 'git', 'r', '', '', 'main', 'true', 60, 'i', 1, '', 0, 'green', '', '2026-01-01T00:00:00.000Z')`,
		`INSERT INTO outpost_tasks (id, number, title, workspace_id, base_branch, branch, agent, model, prompt, owner_id, account_id, state, created_at)
			VALUES ('t1', 1, 't', 'w1', 'main', 'outpost/1', 'claude-code', 'm', 'p', 'u', 'a', 'idle', '2026-01-01T00:00:00.000Z')`,
		`INSERT INTO outpost_tasks (id, number, title, workspace_id, base_branch, branch, agent, model, prompt, owner_id, account_id, state, created_at, proxy_secret)
			VALUES ('t2', 2, 't', 'w1', 'main', 'outpost/2', 'claude-code', 'm', 'p', 'u', 'a', 'idle', '2026-01-01T00:00:00.000Z', 'kept')`,
	} {
		if _, err := db.SqlDB.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := store.Migrate(ctx, db.SqlDB); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	var one, two string
	if err := db.SqlDB.QueryRow(`SELECT (SELECT proxy_secret FROM outpost_tasks WHERE number = 1), (SELECT proxy_secret FROM outpost_tasks WHERE number = 2)`).
		Scan(&one, &two); err != nil {
		t.Fatal(err)
	}
	if len(one) != 48 || strings.Trim(one, "0123456789abcdef") != "" || two != "kept" {
		t.Fatalf("the proxy secrets after the migration: %q and %q, want 48 hex characters and the one kept", one, two)
	}
}

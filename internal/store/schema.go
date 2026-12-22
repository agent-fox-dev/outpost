// Package store keeps Outpost's own tables in apikit's SQLite database.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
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
	// updated_by is NULL when the admin token wrote the row. The column
	// workspaces is added by columns below.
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
	// outpost_workspaces holds the registered workspaces: the repositories
	// on their hubs that agent work happens in. name is unique. hub_url is
	// '' for a plain Git workspace; credential_user is '' except on plain
	// Git. credential is the hub's token sealed by the vault, never the
	// token itself, and NULL when the workspace has none. items_allowed,
	// weak_policy and paused are 0 or 1. models is a JSON object mapping a
	// role to its {model, provider}. id is a UUID v4; created_at is RFC
	// 3339 UTC with milliseconds. created_by is NULL when the admin token
	// registered the workspace. hub_rules is a JSON array of the path rules
	// of the hub's own policy, as the workspace lists them, stored whenever
	// the policy is read so that reading the workspace does not call the
	// hub.
	`CREATE TABLE IF NOT EXISTS outpost_workspaces (
	id TEXT NOT NULL PRIMARY KEY,
	name TEXT NOT NULL UNIQUE,
	hub TEXT NOT NULL CHECK (hub IN ('parley', 'github', 'gitlab', 'git')),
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
)`,
	// outpost_protected_paths holds the path rules Outpost wrote for a
	// workspace: a glob that waits for the approval of the member
	// approver_id, or that is blocked (block 1, approver_id NULL). A glob
	// has at most one rule per workspace. On Parley the rule is also in the
	// hub's policy, named outpost-<id>. id is a UUID v4; created_at is RFC
	// 3339 UTC with milliseconds, and ties in time are broken by rowid.
	// created_by is NULL when the admin token wrote the rule.
	`CREATE TABLE IF NOT EXISTS outpost_protected_paths (
	id TEXT NOT NULL PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES outpost_workspaces(id) ON DELETE CASCADE,
	glob TEXT NOT NULL,
	approver_id TEXT,
	block INTEGER NOT NULL CHECK ((block = 1) = (approver_id IS NULL)),
	created_at TEXT NOT NULL,
	created_by TEXT REFERENCES users(id) ON DELETE SET NULL,
	UNIQUE (workspace_id, glob)
)`,
	// outpost_tasks holds the members' agent tasks. number is one sequence
	// for the install, so the branch outpost/<number> never collides across
	// workspaces. state is queued, starting, working, idle, asleep, failed
	// or archived; failure is the message of a failed start, NULL
	// otherwise. prompt is
	// the first message, sent once (prompt_sent 1). session_id is Claude
	// Code's session id and agent_session_id Codex's thread id, '' until the
	// agent reported one. account_id is the agent account or team key the
	// task's sessions run on. scripts is the JSON array of the latest
	// start's script runs {name, exit_code, output_tail}. container_id is
	// the engine's id of the task's container, '' before the first start;
	// fork_url is the clone URL of a Parley task fork, '' elsewhere.
	// setup_done is 1 once .agents/setup ran on the task's volume. id is a
	// UUID v4; times are RFC 3339 UTC with milliseconds.
	`CREATE TABLE IF NOT EXISTS outpost_tasks (
	id TEXT NOT NULL PRIMARY KEY,
	number INTEGER NOT NULL UNIQUE,
	title TEXT NOT NULL,
	workspace_id TEXT NOT NULL REFERENCES outpost_workspaces(id),
	base_branch TEXT NOT NULL,
	branch TEXT NOT NULL,
	agent TEXT NOT NULL CHECK (agent IN ('claude-code', 'codex')),
	model TEXT NOT NULL,
	prompt TEXT NOT NULL,
	session_id TEXT NOT NULL DEFAULT '',
	agent_session_id TEXT NOT NULL DEFAULT '',
	owner_id TEXT NOT NULL,
	account_id TEXT NOT NULL,
	state TEXT NOT NULL,
	failure TEXT,
	scripts TEXT NOT NULL DEFAULT '[]',
	container_id TEXT NOT NULL DEFAULT '',
	fork_url TEXT NOT NULL DEFAULT '',
	setup_done INTEGER NOT NULL DEFAULT 0,
	prompt_sent INTEGER NOT NULL DEFAULT 0,
	archived_at TEXT,
	files_deleted_at TEXT,
	created_at TEXT NOT NULL
)`,
	// A member lists their own tasks.
	`CREATE INDEX IF NOT EXISTS outpost_tasks_owner ON outpost_tasks (owner_id, number)`,
	// outpost_transcript holds every task's transcript: one row per event,
	// numbered from 1 without gaps within its task. kind is user, agent,
	// tool, result, script, notice or guard; data is the JSON object of the kind's
	// fields. author is the sending member's user id for a user event and
	// NULL otherwise. at is RFC 3339 UTC with milliseconds.
	`CREATE TABLE IF NOT EXISTS outpost_transcript (
	task_id TEXT NOT NULL REFERENCES outpost_tasks(id) ON DELETE CASCADE,
	seq INTEGER NOT NULL,
	at TEXT NOT NULL,
	kind TEXT NOT NULL CHECK (kind IN ('user', 'agent', 'tool', 'result', 'script', 'notice', 'guard', 'turn')),
	author TEXT,
	data TEXT NOT NULL,
	PRIMARY KEY (task_id, seq)
)`,
	// outpost_messages holds the messages members sent to tasks. mode is
	// queue or steer, as sent. state is queued until the message is
	// delivered to the agent (delivered, with delivered_at), withdrawn by
	// its sender, or cancelled with its task; queued messages are delivered
	// oldest first, one per turn. author_id is the sender's user id. id is
	// a UUID v4; times are RFC 3339 UTC with milliseconds.
	`CREATE TABLE IF NOT EXISTS outpost_messages (
	id TEXT NOT NULL PRIMARY KEY,
	task_id TEXT NOT NULL REFERENCES outpost_tasks(id) ON DELETE CASCADE,
	author_id TEXT NOT NULL,
	text TEXT NOT NULL,
	mode TEXT NOT NULL CHECK (mode IN ('queue', 'steer')),
	state TEXT NOT NULL CHECK (state IN ('queued', 'delivered', 'cancelled', 'withdrawn')),
	created_at TEXT NOT NULL,
	delivered_at TEXT
)`,
	// outpost_notify_events is what happened that people are told of: a
	// request or a decision addressed to them, an answer, a workspace
	// turning red or held, a check-in that failed. link is a path relative
	// to the server's URL.
	`CREATE TABLE IF NOT EXISTS outpost_notify_events (
	id TEXT NOT NULL PRIMARY KEY,
	type TEXT NOT NULL,
	title TEXT NOT NULL,
	body TEXT NOT NULL,
	link TEXT NOT NULL,
	created_at TEXT NOT NULL
)`,
	// outpost_notifications is an event told to one member.
	`CREATE TABLE IF NOT EXISTS outpost_notifications (
	id TEXT NOT NULL PRIMARY KEY,
	event_id TEXT NOT NULL REFERENCES outpost_notify_events(id),
	user_id TEXT NOT NULL,
	created_at TEXT NOT NULL
)`,
	// outpost_deliveries is a notification for a member's webhook, or an
	// event for the server's notify command, until it is delivered or has
	// failed four times.
	`CREATE TABLE IF NOT EXISTS outpost_deliveries (
	id TEXT NOT NULL PRIMARY KEY,
	notification_id TEXT,
	event_id TEXT,
	target TEXT NOT NULL CHECK (target IN ('webhook', 'command')),
	state TEXT NOT NULL CHECK (state IN ('pending', 'delivered', 'failed')),
	attempts INTEGER NOT NULL DEFAULT 0,
	next_at TEXT NOT NULL,
	last_error TEXT NOT NULL DEFAULT ''
)`,
	`CREATE INDEX IF NOT EXISTS outpost_deliveries_due ON outpost_deliveries (state, next_at)`,
	// outpost_notify_settings is a member's notification settings: browser
	// is a JSON object of type to bool (a type absent is on), webhook_types
	// a JSON array, webhook_secret sealed with the vault.
	`CREATE TABLE IF NOT EXISTS outpost_notify_settings (
	user_id TEXT NOT NULL PRIMARY KEY,
	browser TEXT NOT NULL DEFAULT '{}',
	webhook_url TEXT,
	webhook_types TEXT NOT NULL DEFAULT '[]',
	webhook_secret BLOB
)`,
	// outpost_asks holds what agents and the item engine ask people:
	// requests (type request, kind question, choice or confirm) and
	// decisions (type decision, kind of package decisions). text is a
	// request's question or a decision's title; options is a JSON array of
	// strings. A request's or decision's state is open until its addressee
	// answers it or its task is archived (cancelled).
	// The hosts a verdict allowed a task to reach, beyond its workspace's.
	// outpost_task_access holds a task's general access: private (the
	// default, also for a task with no row), team_watch or team_drive.
	`CREATE TABLE IF NOT EXISTS outpost_task_access (
	task_number INTEGER PRIMARY KEY,
	general TEXT NOT NULL CHECK (general IN ('private', 'team_watch', 'team_drive'))
)`,
	// outpost_task_grants holds the members' grants on tasks: watcher or
	// driver.
	`CREATE TABLE IF NOT EXISTS outpost_task_grants (
	task_number INTEGER NOT NULL,
	user_id TEXT NOT NULL,
	role TEXT NOT NULL CHECK (role IN ('watcher', 'driver')),
	PRIMARY KEY (task_number, user_id)
)`,
	`CREATE INDEX IF NOT EXISTS outpost_task_grants_user ON outpost_task_grants (user_id)`,
	// outpost_notes holds the notes for a subject's next session: a task
	// (subject_ref its number) or an item (its ref). state is pending
	// until the note is delivered.
	`CREATE TABLE IF NOT EXISTS outpost_notes (
	id TEXT NOT NULL PRIMARY KEY,
	subject_kind TEXT NOT NULL CHECK (subject_kind IN ('task', 'item')),
	subject_ref TEXT NOT NULL,
	author_id TEXT NOT NULL,
	text TEXT NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('pending', 'delivered')),
	created_at TEXT NOT NULL,
	delivered_at TEXT
)`,
	`CREATE INDEX IF NOT EXISTS outpost_notes_subject ON outpost_notes (subject_kind, subject_ref, state, created_at)`,
	// outpost_task_comments holds the comments on lines of tasks' diffs.
	`CREATE TABLE IF NOT EXISTS outpost_task_comments (
	id TEXT NOT NULL PRIMARY KEY,
	task_number INTEGER NOT NULL,
	author_id TEXT NOT NULL,
	path TEXT NOT NULL,
	line INTEGER NOT NULL CHECK (line >= 1),
	text TEXT NOT NULL,
	created_at TEXT NOT NULL
)`,
	// outpost_task_thread orders a task's notes, comments and mentions:
	// one row each, ref_id the note's, comment's or mention's id.
	`CREATE TABLE IF NOT EXISTS outpost_task_thread (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_number INTEGER NOT NULL,
	type TEXT NOT NULL CHECK (type IN ('note', 'comment', 'mention')),
	ref_id TEXT NOT NULL,
	created_at TEXT NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS outpost_task_thread_task ON outpost_task_thread (task_number, id)`,
	// outpost_proxy_ca holds the egress proxy's CA: one row, its
	// certificate in DER and its key in PKCS #8 DER sealed by the vault.
	`CREATE TABLE IF NOT EXISTS outpost_proxy_ca (
	id INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
	cert BLOB NOT NULL,
	sealed_key BLOB NOT NULL,
	created_at TEXT NOT NULL
)`,
	// outpost_task_mentions is each task's history of mentions: the member
	// mentioned, by whom, in what kind of text (message, note or comment),
	// its excerpt, and its state, delivered, pending_grant (the owner is
	// asked to grant the member watch access) or refused.
	`CREATE TABLE IF NOT EXISTS outpost_task_mentions (
	id TEXT NOT NULL PRIMARY KEY,
	task_number INTEGER NOT NULL,
	user_id TEXT NOT NULL,
	by_id TEXT NOT NULL,
	kind TEXT NOT NULL CHECK (kind IN ('message', 'note', 'comment')),
	excerpt TEXT NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('delivered', 'pending_grant', 'refused')),
	created_at TEXT NOT NULL
)`,
	// outpost_mentions is the members' inbox of mentions: one entry for each
	// delivered mention, until its member removes it.
	`CREATE TABLE IF NOT EXISTS outpost_mentions (
	id TEXT NOT NULL PRIMARY KEY,
	user_id TEXT NOT NULL,
	task_mention_id TEXT NOT NULL,
	created_at TEXT NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS outpost_mentions_user ON outpost_mentions (user_id, created_at)`,
	// outpost_task_diffs holds each task's diff as it was when its last
	// session stopped: the JSON of the diff, taken at snapshot_at.
	`CREATE TABLE IF NOT EXISTS outpost_task_diffs (
	task_number INTEGER PRIMARY KEY,
	diff TEXT NOT NULL,
	snapshot_at TEXT NOT NULL
)`,
	`CREATE TABLE IF NOT EXISTS outpost_task_hosts (
		task_number INTEGER NOT NULL,
		host        TEXT NOT NULL,
		PRIMARY KEY (task_number, host)
	)`,
	// outpost_guard_actions holds the tool calls the guard was asked
	// about that it did not allow at once: a risky action of an auto turn,
	// held until the reviewer or the owner decides it. kind is push,
	// network or write; git_push marks a push from `git push`, which the
	// pre-push check of a ref it named consumes once allowed. That check is
	// then stored allowed, and an allowed pre-push check or push the egress
	// proxy held is consumed by the proxy's push of its refs; call is the
	// hook's JSON. state
	// is held, asked (the owner was asked through request_id), allowed or
	// refused; by is mode, rules, reviewer or the deciding member's
	// username, and review the reviewer's reason for a refusal.
	// created_at and decided_at are RFC 3339 UTC with milliseconds.
	`CREATE TABLE IF NOT EXISTS outpost_guard_actions (
	id TEXT NOT NULL PRIMARY KEY,
	task_number INTEGER NOT NULL,
	turn INTEGER NOT NULL,
	kind TEXT NOT NULL CHECK (kind IN ('push', 'network', 'write')),
	git_push INTEGER NOT NULL DEFAULT 0,
	consumed INTEGER NOT NULL DEFAULT 0,
	summary TEXT NOT NULL,
	host TEXT NOT NULL DEFAULT '',
	call TEXT NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('held', 'asked', 'allowed', 'refused')),
	by TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	review TEXT NOT NULL DEFAULT '',
	request_id TEXT,
	created_at TEXT NOT NULL,
	decided_at TEXT
)`,
	`CREATE INDEX IF NOT EXISTS outpost_guard_actions_task ON outpost_guard_actions (task_number, state, created_at)`,
	`CREATE TABLE IF NOT EXISTS outpost_asks (
	id TEXT NOT NULL PRIMARY KEY,
	type TEXT NOT NULL CHECK (type IN ('request', 'decision')),
	task_number INTEGER,
	item_ref TEXT,
	kind TEXT NOT NULL,
	text TEXT NOT NULL,
	body TEXT NOT NULL DEFAULT '',
	options TEXT NOT NULL DEFAULT '[]',
	to_id TEXT NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('open', 'answered', 'cancelled')),
	answer TEXT,
	comment TEXT,
	answered_by TEXT,
	answered_at TEXT,
	source TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
)`,
	// The inbox reads a member's open asks, oldest first; the status a
	// task's.
	`CREATE INDEX IF NOT EXISTS outpost_asks_to ON outpost_asks (to_id, state, created_at)`,
	`CREATE INDEX IF NOT EXISTS outpost_asks_task ON outpost_asks (task_number, state, created_at)`,
	// A task's queue is read oldest first.
	`CREATE INDEX IF NOT EXISTS outpost_messages_task ON outpost_messages (task_id, state, created_at)`,
	// outpost_events records every change clients follow, each written in
	// its change's transaction. AUTOINCREMENT never reuses an id, so ids
	// order the events as their changes committed. at is RFC 3339 UTC with
	// milliseconds. A task's event holds task_number and owner_id, the
	// task's owner, who may see it; a workspace's holds workspace_id. data
	// is the JSON object of the type's fields.
	`CREATE TABLE IF NOT EXISTS outpost_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	at TEXT NOT NULL,
	type TEXT NOT NULL,
	task_number INTEGER,
	workspace_id TEXT,
	owner_id TEXT,
	data TEXT NOT NULL
)`,
	// A stream filtered to one task reads that task's events in order.
	`CREATE INDEX IF NOT EXISTS outpost_events_task ON outpost_events (task_number, id)`,
	// The pruner deletes events by their time.
	`CREATE INDEX IF NOT EXISTS outpost_events_at ON outpost_events (at)`,
	// outpost_events_state holds one row: pruned_through is the highest
	// event id the pruner deleted, 0 before it deleted any.
	`CREATE TABLE IF NOT EXISTS outpost_events_state (
	id INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
	pruned_through INTEGER NOT NULL
)`,
	`INSERT OR IGNORE INTO outpost_events_state (id, pruned_through) VALUES (1, 0)`,
	// outpost_session_tokens records the personal access tokens issued to
	// task sessions: token_id is the pats row's, task_number the task the
	// token is limited to. Times are written as apikit writes them; a
	// revoked token has revoked_at.
	`CREATE TABLE IF NOT EXISTS outpost_session_tokens (
	token_id TEXT NOT NULL PRIMARY KEY,
	task_number INTEGER NOT NULL,
	issued_at TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	revoked_at TEXT
)`,
	`CREATE INDEX IF NOT EXISTS outpost_session_tokens_task ON outpost_session_tokens (task_number)`,
	// outpost_checkins holds the check-ins scheduled for tasks: at next_at
	// the message "Check-in: <note>" is sent to task task_number. A
	// repeating check-in has every_minutes and until, the last time it may
	// fall due; a single one has neither. state is scheduled until it is
	// delivered for the last time (done) or cancelled, by its task's owner,
	// its agent or the task's archive. created_by is the user id of the
	// credential that scheduled it. Times are RFC 3339 UTC with
	// milliseconds, on the server's clock of the task rules.
	`CREATE TABLE IF NOT EXISTS outpost_checkins (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_number INTEGER NOT NULL,
	next_at TEXT NOT NULL,
	every_minutes INTEGER,
	until TEXT,
	note TEXT NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('scheduled', 'done', 'cancelled')),
	created_at TEXT NOT NULL,
	created_by TEXT NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS outpost_checkins_task ON outpost_checkins (task_number, state)`,
	`CREATE INDEX IF NOT EXISTS outpost_checkins_due ON outpost_checkins (state, next_at)`,
	// outpost_ci_waits holds the waits for CI of task task_number: the
	// commit sha the branch ref pointed at when the wait started. state is
	// waiting until the hub reports every check completed (passed or
	// failed), 60 minutes pass (timed_out) or the ref moves to another
	// commit (replaced, by a new wait on it), with finished_at. Times are
	// RFC 3339 UTC with milliseconds, on the server's clock of the task
	// rules.
	`CREATE TABLE IF NOT EXISTS outpost_ci_waits (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_number INTEGER NOT NULL,
	ref TEXT NOT NULL,
	sha TEXT NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('waiting', 'passed', 'failed', 'timed_out', 'replaced')),
	started_at TEXT NOT NULL,
	finished_at TEXT
)`,
	`CREATE INDEX IF NOT EXISTS outpost_ci_waits_state ON outpost_ci_waits (state, id)`,
	// outpost_tickets holds the tickets of previews and terminals, each
	// stored as the hex SHA-256 of the ticket, never the ticket: kind,
	// task_number, the user it was minted for, the port of a preview (NULL
	// for a terminal), expires_at and, for a terminal, used_at once used.
	// Times are RFC 3339 UTC with milliseconds, on the clock of the task
	// rules.
	`CREATE TABLE IF NOT EXISTS outpost_tickets (
	ticket_hash TEXT PRIMARY KEY,
	kind TEXT NOT NULL CHECK (kind IN ('preview', 'terminal')),
	task_number INTEGER NOT NULL,
	user_id TEXT NOT NULL,
	port INTEGER,
	expires_at TEXT NOT NULL,
	used_at TEXT
)`,
	`CREATE INDEX IF NOT EXISTS outpost_tickets_expiry ON outpost_tickets (expires_at)`,
	// outpost_items holds the work items, numbered across the install.
	// state is new, planning, ready, implementing, reviewing, landing,
	// verifying, publishing, done or abandoned, with no CHECK so that
	// later states need no rebuild; hold is '', paused or taken_over.
	// package is the JSON {spec_id, spec_name, spec_dir, title, status,
	// head} of the item's package, NULL before it has one;
	// package_number the number reserved for it ('' before). issue is the
	// JSON {number, url} of an imported issue, source_task the promoted
	// task's number, parent the item a split made this one from. mode is
	// full. failed_step is the step a session_failed decision is about;
	// step_due the step the loop starts next (planner, reviewer, revision,
	// activation, given_back, implementer, gate, code_review or rework;
	// '' for none). waits_noticed is 1 once the notice
	// that planning waits for an account was added. review_round counts
	// the reviews since the last person's answer; findings_count the
	// findings files written, findings the JSON findings the next
	// revision is given (NULL for none). change is the JSON {number, url, node_id,
	// draft} of the item's draft change. Times are RFC 3339 UTC with
	// milliseconds, on the server's clock.
	`CREATE TABLE IF NOT EXISTS outpost_items (
	number INTEGER PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES outpost_workspaces(id),
	kind TEXT NOT NULL CHECK (kind IN ('feature', 'defect', 'change')),
	title TEXT NOT NULL,
	text TEXT NOT NULL,
	state TEXT NOT NULL,
	hold TEXT NOT NULL DEFAULT '' CHECK (hold IN ('', 'paused', 'taken_over')),
	owner_id TEXT NOT NULL,
	package TEXT,
	package_number TEXT NOT NULL DEFAULT '',
	branch TEXT NOT NULL,
	fork_url TEXT NOT NULL DEFAULT '',
	plan_approval INTEGER NOT NULL DEFAULT 1,
	issue TEXT,
	source_task INTEGER,
	parent INTEGER,
	mode TEXT NOT NULL DEFAULT 'full',
	failed_step TEXT NOT NULL DEFAULT '',
	step_due TEXT NOT NULL DEFAULT '',
	waits_noticed INTEGER NOT NULL DEFAULT 0,
	review_round INTEGER NOT NULL DEFAULT 0,
	change TEXT,
	findings_count INTEGER NOT NULL DEFAULT 0,
	findings TEXT,
	proxy_secret TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS outpost_items_workspace ON outpost_items (workspace_id, number)`,
	// outpost_item_notices holds what Outpost tells about an item.
	`CREATE TABLE IF NOT EXISTS outpost_item_notices (
	id TEXT NOT NULL PRIMARY KEY,
	item_number INTEGER NOT NULL,
	text TEXT NOT NULL,
	created_at TEXT NOT NULL
)`,
	// outpost_item_thread orders an item's notices and notes: one row
	// each, ref_id the notice's or the note's id.
	`CREATE TABLE IF NOT EXISTS outpost_item_thread (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	item_number INTEGER NOT NULL,
	type TEXT NOT NULL CHECK (type IN ('notice', 'note')),
	ref_id TEXT NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS outpost_item_thread_item ON outpost_item_thread (item_number, id)`,
	// outpost_item_sessions holds an item's one-shot sessions: the step
	// (one of those step_due names; later packages add theirs), the state
	// (running, ended or failed), the container it ran in, the JSON result
	// it left, and when it started and ended.
	`CREATE TABLE IF NOT EXISTS outpost_item_sessions (
	id TEXT NOT NULL PRIMARY KEY,
	item_number INTEGER NOT NULL,
	step TEXT NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('running', 'ended', 'failed')),
	container_id TEXT NOT NULL DEFAULT '',
	result TEXT,
	started_at TEXT NOT NULL,
	ended_at TEXT
)`,
	`CREATE INDEX IF NOT EXISTS outpost_item_sessions_item ON outpost_item_sessions (item_number, state)`,
	// outpost_done_entries holds the entries of the inbox section done:
	// an item of the member's that finished, its change (JSON, NULL for
	// none), the commit its landing made and the tokens its sessions
	// spent. The member removes an entry; the item keeps its history.
	`CREATE TABLE IF NOT EXISTS outpost_done_entries (
	id TEXT NOT NULL PRIMARY KEY,
	user_id TEXT NOT NULL,
	item_number INTEGER NOT NULL,
	change TEXT,
	commit_sha TEXT NOT NULL,
	tokens INTEGER NOT NULL,
	created_at TEXT NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS outpost_done_entries_user ON outpost_done_entries (user_id, created_at)`,
	// outpost_item_versions holds the versions Outpost counted of an
	// item's branch, numbered from 1 per item: the head's sha, on Parley
	// the change's version of it (NULL when the hub gave none),
	// hub_version_asks how often the hub was asked again for a version it
	// did not give (-1 when none is awaited: off Parley, without a change,
	// or once the item was told it has none), the gate's state (pending,
	// passed, failed or blocked) and the review's (pending, passed, failed
	// or skipped), each with the summary reported with it.
	`CREATE TABLE IF NOT EXISTS outpost_item_versions (
	item_number INTEGER NOT NULL,
	version INTEGER NOT NULL,
	sha TEXT NOT NULL,
	hub_version INTEGER,
	hub_version_asks INTEGER NOT NULL DEFAULT -1,
	gate TEXT NOT NULL DEFAULT 'pending',
	gate_summary TEXT NOT NULL DEFAULT '',
	review TEXT NOT NULL DEFAULT 'pending',
	review_summary TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	PRIMARY KEY (item_number, version)
)`,
	// outpost_item_transcript holds the events of the items' sessions:
	// type is the agent event's kind, data its JSON.
	`CREATE TABLE IF NOT EXISTS outpost_item_transcript (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id TEXT NOT NULL,
	type TEXT NOT NULL,
	data TEXT NOT NULL,
	created_at TEXT NOT NULL
)`,
	// outpost_item_lands holds every land attempt of an item: the version
	// it tried, its attempt number across the item's attempts, its result
	// (landed, conflict, failed or policy_blocked) and the hub's reason.
	`CREATE TABLE IF NOT EXISTS outpost_item_lands (
	item_number INTEGER NOT NULL,
	version INTEGER NOT NULL,
	attempt INTEGER NOT NULL,
	result TEXT NOT NULL CHECK (result IN ('landed', 'conflict', 'failed', 'policy_blocked')),
	reason TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	PRIMARY KEY (item_number, attempt)
)`,
	// outpost_item_approvals holds the approvals a version of an item
	// needs before it lands: one per approver of the protected paths it
	// touches, with those of its paths (a JSON array), the decision asked
	// and its state, open, approved or rejected.
	`CREATE TABLE IF NOT EXISTS outpost_item_approvals (
	item_number INTEGER NOT NULL,
	version INTEGER NOT NULL,
	approver_id TEXT NOT NULL,
	paths TEXT NOT NULL,
	decision_id TEXT NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('open', 'approved', 'rejected')),
	created_at TEXT NOT NULL,
	PRIMARY KEY (item_number, version, approver_id)
)`,
	// outpost_offers is a proposal to hand a task or item (kind, ref its
	// number) from its owner to a member: open until the member answers
	// its request (accepted or declined) or the owner withdraws it. One is
	// open per task or item.
	`CREATE TABLE IF NOT EXISTS outpost_offers (
	id TEXT NOT NULL PRIMARY KEY,
	kind TEXT NOT NULL CHECK (kind IN ('task', 'item')),
	ref INTEGER NOT NULL,
	from_id TEXT NOT NULL,
	to_id TEXT NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('open', 'accepted', 'declined', 'withdrawn')),
	request_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	decided_at TEXT
)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS outpost_offers_open ON outpost_offers (kind, ref) WHERE state = 'open'`,
	// outpost_spawn_counts counts the children the team's tasks spawned
	// on each UTC day (YYYY-MM-DD).
	`CREATE TABLE IF NOT EXISTS outpost_spawn_counts (
	team TEXT NOT NULL,
	day TEXT NOT NULL,
	count INTEGER NOT NULL,
	PRIMARY KEY (team, day)
)`,
	// outpost_rules is an answer written down as a rule in a workspace's
	// repository: the task (task_number) or item (item_ref) whose ask was
	// answered, the form (adr, steering or decision), the file's path, the
	// branch rule-<id> and the change opened from it (JSON {number, url,
	// node_id}, NULL where the hub has none), the rule's text, its state
	// (proposed while its author decides, approved, landed or discarded)
	// and why it did not land (reason), the commit its landing made, the
	// branch's head and, on Parley, the change's version of that head, the
	// author, and the open rule decision.
	`CREATE TABLE IF NOT EXISTS outpost_rules (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL,
	task_number INTEGER,
	item_ref TEXT NOT NULL DEFAULT '',
	form TEXT NOT NULL CHECK (form IN ('adr', 'steering', 'decision')),
	path TEXT NOT NULL DEFAULT '',
	branch TEXT NOT NULL DEFAULT '',
	change TEXT,
	text TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL CHECK (state IN ('proposed', 'approved', 'landed', 'discarded')),
	reason TEXT NOT NULL DEFAULT '',
	commit_sha TEXT NOT NULL DEFAULT '',
	head_sha TEXT NOT NULL DEFAULT '',
	hub_version INTEGER,
	author_id TEXT NOT NULL,
	decision_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
)`,
	// outpost_issue_updates is the queue of what items' issues are told:
	// told is what of the item (plans, done, reverted, abandoned), kind a
	// comment or a close (whose body, when not '', is its comment),
	// then_close a comment whose close is queued once it is sent; a
	// pending row is tried at next_at, again 2, 5 and 10 minutes after
	// first_at, then failed with its reason.
	`CREATE TABLE IF NOT EXISTS outpost_issue_updates (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	item_number INTEGER NOT NULL,
	issue INTEGER NOT NULL,
	told TEXT NOT NULL,
	kind TEXT NOT NULL CHECK (kind IN ('comment', 'close')),
	body TEXT NOT NULL,
	then_close INTEGER NOT NULL DEFAULT 0,
	attempts INTEGER NOT NULL DEFAULT 0,
	first_at TEXT,
	next_at TEXT NOT NULL,
	state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'sent', 'failed')),
	reason TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS outpost_issue_updates_due ON outpost_issue_updates (state, next_at)`,
	// outpost_turn_usage is the usage a task's turn reported in its
	// result: the turn's number, the account it ran on and the member who
	// owns that account (NULL for a team key), and when it finished.
	`CREATE TABLE IF NOT EXISTS outpost_turn_usage (
	task_number INTEGER NOT NULL,
	turn INTEGER NOT NULL,
	user_id TEXT,
	account_id TEXT NOT NULL,
	input_tokens INTEGER NOT NULL,
	output_tokens INTEGER NOT NULL,
	created_at TEXT NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS outpost_turn_usage_at ON outpost_turn_usage (created_at)`,
	// outpost_item_moves is every move of an item: its states before and
	// after, the event and when.
	`CREATE TABLE IF NOT EXISTS outpost_item_moves (
	item_number INTEGER NOT NULL,
	from_state TEXT NOT NULL,
	to_state TEXT NOT NULL,
	event TEXT NOT NULL,
	at TEXT NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS outpost_item_moves_at ON outpost_item_moves (at)`,
	// outpost_brief_settings is a member's daily brief: the local time
	// HH:MM (NULL while it is off), the time zone, and when the last
	// brief was sent.
	`CREATE TABLE IF NOT EXISTS outpost_brief_settings (
	user_id TEXT NOT NULL PRIMARY KEY,
	time TEXT,
	tz TEXT NOT NULL DEFAULT 'UTC',
	last_sent_at TEXT
)`,
}

// columns are the columns added to tables that released databases already
// hold, each added by AddColumn when it is missing.
var columns = []struct{ table, column, decl string }{
	// outpost_secrets.workspaces is the JSON array of the ids of the
	// workspaces a team secret is limited to; [] gives it to every
	// workspace. A personal secret's is always [].
	{"outpost_secrets", "workspaces", `TEXT NOT NULL DEFAULT '[]'`},
	// outpost_tasks.idle_timeout_m is how many minutes after its last turn
	// an idle task may sleep: 5, 10, 15 or 30. last_turn_end_at is when
	// the task last became idle, last_client_at when a person last acted
	// on it (its creation at first); both are on the server's clock of the
	// task rules. woken_by is the reason of a wake whose start has not yet
	// appended its notice, '' otherwise. A task asleep (state asleep) has
	// no container: container_id is ''.
	{"outpost_tasks", "idle_timeout_m", `INTEGER NOT NULL DEFAULT 5`},
	{"outpost_tasks", "last_turn_end_at", `TEXT`},
	{"outpost_tasks", "last_client_at", `TEXT`},
	{"outpost_tasks", "woken_by", `TEXT NOT NULL DEFAULT ''`},
	// outpost_tasks.mode is the task's permission mode, auto or full;
	// turn counts the turns the runner started and turn_mode is the mode
	// the current one started with. proxy_secret is the password of the
	// task's egress proxy credentials.
	{"outpost_tasks", "mode", `TEXT NOT NULL DEFAULT 'auto'`},
	{"outpost_tasks", "turn", `INTEGER NOT NULL DEFAULT 0`},
	{"outpost_tasks", "turn_mode", `TEXT NOT NULL DEFAULT ''`},
	{"outpost_tasks", "proxy_secret", `TEXT NOT NULL DEFAULT ''`},
	// outpost_workspaces.allowed_hosts is the JSON array of the hosts an
	// Admin allows the workspace's tasks to reach.
	{"outpost_workspaces", "allowed_hosts", `TEXT NOT NULL DEFAULT '[]'`},
	// outpost_tasks.services is the JSON array of the services
	// .agents/services.yaml declared at the task's last start,
	// [{name, command, port}], port 0 for none.
	{"outpost_tasks", "services", `TEXT NOT NULL DEFAULT '[]'`},
	// outpost_tasks.held_by is the member who took the held task over;
	// resume_by the member whose resume its next start carries out ('' for
	// none).
	{"outpost_tasks", "held_by", `TEXT NOT NULL DEFAULT ''`},
	{"outpost_tasks", "resume_by", `TEXT NOT NULL DEFAULT ''`},
	// outpost_messages.source is what sent the message: message (a
	// person's), answer, comment, note, prompt, checkin or ci.
	{"outpost_messages", "source", `TEXT NOT NULL DEFAULT 'message'`},
	// outpost_messages.ahead puts a message ahead of the queue: 2 for the
	// notes of a session, 1 for a prompt delivered after them, 0 for the
	// rest, which go oldest first.
	{"outpost_messages", "ahead", `INTEGER NOT NULL DEFAULT 0`},
	// outpost_workspaces.spec_root is 1 when the default branch has the
	// spec root .specs/, spec_version the version speca --version
	// reported in the workspace's image ('' when none was found),
	// spec_supported 1 when that version is supported and spec_problem
	// why it is not ('' when it is), as registration and recheck found
	// them, or an item session since.
	{"outpost_workspaces", "spec_root", `INTEGER NOT NULL DEFAULT 0`},
	{"outpost_workspaces", "spec_version", `TEXT NOT NULL DEFAULT ''`},
	{"outpost_workspaces", "spec_supported", `INTEGER NOT NULL DEFAULT 0`},
	{"outpost_workspaces", "spec_problem", `TEXT NOT NULL DEFAULT ''`},
	// outpost_items.ended_at is when the item became done or abandoned,
	// NULL before; files_deleted_at when the sweep deleted its volume,
	// NULL before.
	{"outpost_items", "ended_at", `TEXT`},
	{"outpost_items", "files_deleted_at", `TEXT`},
	// outpost_items.base_sha is the commit the item's work is counted
	// from: the head its branch was made at, or had, when its first
	// implementer started ('' before). deps_checked_at_sha is the default
	// branch's head the item's dependencies were last checked at ('' for
	// never), and deps_waiting the first of them that was not finished
	// then, whose notice the item has ('' when every one was).
	{"outpost_items", "base_sha", `TEXT NOT NULL DEFAULT ''`},
	{"outpost_items", "deps_checked_at_sha", `TEXT NOT NULL DEFAULT ''`},
	{"outpost_items", "deps_waiting", `TEXT NOT NULL DEFAULT ''`},
	// outpost_items.review_objections counts the reviewer's objections to
	// the item's versions in a row, re-reviews included, since an
	// agreement or a person's answer. review_replies is the JSON array of
	// the replies {id, action, text} of a rework that changed nothing,
	// which the next review is given (NULL for none).
	{"outpost_items", "review_objections", `INTEGER NOT NULL DEFAULT 0`},
	{"outpost_items", "review_replies", `TEXT`},
	// outpost_workspaces.landing_item is the item whose landing the
	// workspace holds, from its land attempt until it is done or goes
	// back (NULL for none); healthy_sha the last head of the default
	// branch the health command passed on ('' for none); sync_failures
	// the failed syncs in a row since the last that worked.
	{"outpost_workspaces", "landing_item", `INTEGER`},
	{"outpost_workspaces", "healthy_sha", `TEXT NOT NULL DEFAULT ''`},
	{"outpost_workspaces", "sync_failures", `INTEGER NOT NULL DEFAULT 0`},
	// outpost_items.landing_at is when the item last moved into landing
	// (NULL before), which orders the landings; landed_sha the commit its
	// landing made ('' before). repair_of is the item a repair item
	// repairs (NULL for any other item), reverted_at when the item's
	// landing was reverted (NULL for none). land_failures and conflicts
	// count the failed and the conflicting land attempts in a row.
	{"outpost_items", "landing_at", `TEXT`},
	{"outpost_items", "landed_sha", `TEXT NOT NULL DEFAULT ''`},
	{"outpost_items", "repair_of", `INTEGER`},
	{"outpost_items", "reverted_at", `TEXT`},
	{"outpost_items", "land_failures", `INTEGER NOT NULL DEFAULT 0`},
	{"outpost_items", "conflicts", `INTEGER NOT NULL DEFAULT 0`},
	// health_output is the health command's failure that the item's
	// landing caused ('' for none), revert_due 1 while its landing waits
	// to be reverted, and revert_sha the commit that reverted it ('' for
	// none), which a re-applied plan reverts in turn.
	{"outpost_items", "health_output", `TEXT NOT NULL DEFAULT ''`},
	// outpost_items.abandoned_by is the user who abandoned the item, ''
	// for Outpost itself or an item not abandoned.
	{"outpost_items", "abandoned_by", `TEXT NOT NULL DEFAULT ''`},
	{"outpost_items", "revert_due", `INTEGER NOT NULL DEFAULT 0`},
	{"outpost_items", "revert_sha", `TEXT NOT NULL DEFAULT ''`},
	// outpost_item_sessions.input_tokens and output_tokens sum the usage
	// of the session's agent results, cache tokens left out.
	{"outpost_item_sessions", "input_tokens", `INTEGER NOT NULL DEFAULT 0`},
	{"outpost_item_sessions", "output_tokens", `INTEGER NOT NULL DEFAULT 0`},
	// outpost_tasks.parent_kind and parent name the task or item whose
	// agent made the task; outpost_items.parent_kind the kind of an
	// item's parent, an item (a split) unless a task's agent spawned it.
	{"outpost_tasks", "parent_kind", `TEXT`},
	{"outpost_tasks", "parent", `INTEGER`},
	{"outpost_items", "parent_kind", `TEXT NOT NULL DEFAULT 'item'`},
	// outpost_tasks.restart_due is 1 once the task changed hands: its
	// agent is restarted on the new owner's account and secrets before
	// its next turn.
	{"outpost_tasks", "restart_due", `INTEGER NOT NULL DEFAULT 0`},
	// outpost_items.offer_id is the offer an item created for another
	// member waits on, and offer_plan whether it plans once accepted.
	{"outpost_items", "offer_id", `TEXT NOT NULL DEFAULT ''`},
	{"outpost_items", "offer_plan", `INTEGER NOT NULL DEFAULT 0`},
	// base_sha is the commit a spawned child starts from, and result_sent
	// whether its first result went to its parent.
	{"outpost_tasks", "base_sha", `TEXT NOT NULL DEFAULT ''`},
	{"outpost_tasks", "result_sent", `INTEGER NOT NULL DEFAULT 0`},
	{"outpost_items", "base_sha", `TEXT NOT NULL DEFAULT ''`},
	{"outpost_items", "result_sent", `INTEGER NOT NULL DEFAULT 0`},
}

// Migrate creates every Outpost table that does not exist yet, then adds
// every column a table lacks.
func Migrate(ctx context.Context, db *sql.DB) error {
	for _, stmt := range schema {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("creating Outpost's tables: %w", err)
		}
	}
	for _, c := range columns {
		if err := AddColumn(ctx, db, c.table, c.column, c.decl); err != nil {
			return err
		}
	}
	if err := allowTranscriptKinds(ctx, db); err != nil {
		return err
	}
	if err := allowGitLabHub(ctx, db); err != nil {
		return err
	}
	if err := giveProxySecrets(ctx, db); err != nil {
		return err
	}
	// A codex task can only run in full mode, also one stored before
	// modes existed.
	if _, err := db.ExecContext(ctx, `UPDATE outpost_tasks SET mode = 'full' WHERE agent = 'codex' AND mode <> 'full'`); err != nil {
		return fmt.Errorf("setting the codex tasks' mode: %w", err)
	}
	return nil
}

// allowTranscriptKinds rebuilds a transcript table created before guard
// or turn events existed, whose kind check refuses them: SQLite cannot
// change a table's check in place.
func allowTranscriptKinds(ctx context.Context, db *sql.DB) error {
	var ddl string
	if err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'outpost_transcript'`).Scan(&ddl); err != nil {
		return fmt.Errorf("reading the transcript's table: %w", err)
	}
	if strings.Contains(ddl, "'turn'") {
		return nil
	}
	var create string
	for _, stmt := range schema {
		if strings.HasPrefix(stmt, "CREATE TABLE IF NOT EXISTS outpost_transcript (") {
			create = strings.Replace(stmt, "outpost_transcript (", "outpost_transcript_new (", 1)
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`DROP TABLE IF EXISTS outpost_transcript_new`,
		create,
		`INSERT INTO outpost_transcript_new (task_id, seq, at, kind, author, data) SELECT task_id, seq, at, kind, author, data FROM outpost_transcript`,
		`DROP TABLE outpost_transcript`,
		`ALTER TABLE outpost_transcript_new RENAME TO outpost_transcript`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("letting the transcript hold guard and turn events: %w", err)
		}
	}
	return tx.Commit()
}

// The hub checks of the workspaces' table before GitLab and since.
const (
	hubCheckBefore = "CHECK (hub IN ('parley', 'github', 'git'))"
	hubCheck       = "CHECK (hub IN ('parley', 'github', 'gitlab', 'git'))"
)

// workspacesTable matches the start of the workspaces' table's statement.
var workspacesTable = regexp.MustCompile(`^CREATE TABLE (IF NOT EXISTS )?"?outpost_workspaces"? \(`)

// allowGitLabHub rebuilds a workspaces' table created before GitLab hubs,
// whose hub check refuses them: SQLite cannot change a table's check in
// place. The new table is the old one's own statement, its added columns
// included, with the check widened; its rows are copied as they are. The
// tables that reference workspaces keep their references, which name the
// table, so foreign keys are off on the connection that rebuilds it and
// checked before it commits.
func allowGitLabHub(ctx context.Context, db *sql.DB) error {
	var ddl string
	if err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'outpost_workspaces'`).Scan(&ddl); err != nil {
		return fmt.Errorf("reading the workspaces' table: %w", err)
	}
	if strings.Contains(ddl, hubCheck) {
		return nil
	}
	if !strings.Contains(ddl, hubCheckBefore) || !workspacesTable.MatchString(ddl) {
		return errors.New("the workspaces' table has no hub check Outpost knows to widen")
	}
	create := workspacesTable.ReplaceAllString(strings.Replace(ddl, hubCheckBefore, hubCheck, 1), "CREATE TABLE outpost_workspaces_new (")
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA foreign_keys = ON`); err != nil {
			// A connection left without foreign keys goes back to no
			// one: ErrBadConn makes the pool close it.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`DROP TABLE IF EXISTS outpost_workspaces_new`,
		create,
		`INSERT INTO outpost_workspaces_new SELECT * FROM outpost_workspaces`,
		`DROP TABLE outpost_workspaces`,
		`ALTER TABLE outpost_workspaces_new RENAME TO outpost_workspaces`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("letting the workspaces hold GitLab hubs: %w", err)
		}
	}
	rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return err
	}
	broken := rows.Next()
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("checking the workspaces' foreign keys: %w", err)
	}
	if broken {
		return errors.New("letting the workspaces hold GitLab hubs broke a foreign key")
	}
	return tx.Commit()
}

// giveProxySecrets gives each task stored before the egress proxy existed
// a proxy secret of its own, as a new task gets one: without one, every
// request of its session through the proxy is refused.
func giveProxySecrets(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT id FROM outpost_tasks WHERE proxy_secret = ''`)
	if err != nil {
		return fmt.Errorf("reading the tasks without a proxy secret: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		secret := make([]byte, 24)
		if _, err := rand.Read(secret); err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, `UPDATE outpost_tasks SET proxy_secret = ? WHERE id = ? AND proxy_secret = ''`,
			hex.EncodeToString(secret), id); err != nil {
			return fmt.Errorf("giving a task a proxy secret: %w", err)
		}
	}
	return nil
}

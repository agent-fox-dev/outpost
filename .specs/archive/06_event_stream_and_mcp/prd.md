---
spec_id: "06"
spec_name: "event_stream_and_mcp"
title: "Stream every change to clients and offer Outpost's operations to agents over MCP"
status: "archived"
created_at: "2026-12-19T17:21:53Z"
intent_hash: "a06458f8a512987c938fff488540e8b7613c64b636938699287d87f1699d43a7"
contract_hash:
  requirements.json: "35d29df3892ab03951a5e7052160419f9b1e52fee250e60daeccd28ccb9bd059"
  tasks.json: "3cc9176f56a2623493af2a2a00ec5d4cb50470bfccf4cf15818afe78bab5fa3e"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---

# Stream every change to clients and offer Outpost's operations to agents over MCP

## Intent

Clients must see work as it happens without polling, and agents must be
able to use Outpost the way people do. This package records every state
change as an event, delivers the events a caller may see over a resumable
stream that replays what a reconnecting client missed, serves Outpost's
operations as MCP tools limited by the caller's token, and gives each agent
session its own short-lived token, scoped to its own task, with which the
agent calls those tools.

## Goals

- A client that reconnects with the last event id it saw receives every
  later event it may see, in order, and nothing twice; an id older than the
  7 days kept is answered `410`.
- A transcript line reaches a connected client within 1 s of being stored.
- At least 10 clients can follow one task's stream at once.
- An agent inside a session lists and calls Outpost's tools through MCP,
  with a token that works only for its own task, expires after 1 day, is
  renewed while the session runs and is revoked when the session ends.
- No MCP tool answers a decision.

## Non-goals

- Event types of later packages (check-ins, requests and decisions,
  sharing, work items): each later package publishes its own events through
  this package's `events.Publish` and registers its own tools with
  `mcp.Register`.
- Sharing: here a task's events reach only its owner; `10` widens this.
- The web UI, which consumes this stream: `16`.
- Browser notifications and webhooks: `08`.

## Background

Package `02` serves the API at `/api/v1` on apikit's Echo group with
`team.RequireMember`, the PAT scopes and `api/openapi.yaml`, held to the
routes by `TestOpenAPI_MatchesRoutes`. Packages `03`–`05` add the audit
log, workspaces (`internal/workspaces`, states `green`, `red`, `held`),
and tasks (`internal/tasks`): their states, the transcript with its
sequence numbers, messages, the session runner that starts a task's
container and agent, and `server.Options` with `servertest.WithOptions`.

apikit stores personal access tokens in its `pats` table (`token_id`,
`user_id`, `name`, `secret_hash` as hex SHA-256 of the secret,
`permissions` as a JSON list, `expires_days`, `expires_at`, `revoked_at`,
`created_at`), accepts `ak_pat_<token_id>_<secret>` as a bearer credential,
and answers `401` for a revoked or expired one. apikit has no event-stream
helper and offers no Go function that issues a PAT.

## Requirements

### Events

Every change of a task's state, every transcript event, every message
queued, delivered, withdrawn or cancelled, every task created or archived,
and every change of a workspace's state is recorded as an event in the
same transaction as the change: an id that only grows, a time, a type
(`task.created`, `task.state`, `task.transcript`, `task.message`,
`task.archived`, `workspace.state`), the task number or workspace id, and
data. A task's events are visible to the task's owner; a workspace's to
every member. Events older than 7 days are deleted.

### The stream

`GET /api/v1/events` answers `text/event-stream`. It first sends every
event the caller may see after the id given in the `Last-Event-ID` header
or the `after` parameter, then each new one as it is stored, each as an
SSE event with its id, its type as the event name and its JSON as data,
and a comment line every 15 s while nothing happens. `?task=<number>`
limits the stream to that task. An id older than what is kept answers
`410` "event <id> is older than 7 days; reload"; an id never issued
answers `400` "unknown event id <id>". A client that falls 1000 events
behind is disconnected and reconnects with its last id. The stream needs
the scope `team:read`, and task events also `tasks:read`.

### MCP

`POST /api/v1/mcp` is an MCP server over the Streamable HTTP transport,
answering JSON-RPC 2.0 with `application/json`: `initialize`, `ping`,
`tools/list` and `tools/call`. It authenticates with the caller's bearer
credential like every route (`401` without one). Each tool runs the REST
operation it names with the caller's credential, so a tool is limited by
exactly the scopes and rules of that operation, and answers its JSON, or
an error result with the API's message. The tools of this package:
`list_workspaces`, `get_workspace`, `create_task`, `list_tasks`,
`get_task`, `read_transcript`, `send_message`, `withdraw_message`,
`archive_task`. No tool may run a decision route: `mcp.Register` refuses
one.

### Session tokens

When a task's session starts, Outpost issues a personal access token of
the task's owner for that session: named `session task <number>`, with
the scopes `team:read`, `tasks:read` and `tasks:drive` only, expiring
after 1 day, and recorded with its task. It reaches the agent as the
Outpost MCP server in the agent's configuration, with the URL the
containers reach the server at (`--session-url`, `OUTPOST_SESSION_URL`,
default `http://host.containers.internal:<port>`). A session token can
call only routes of its own task, `GET /workspaces[/<ref>]`, the stream of
its own task and the MCP endpoint; any other route answers `403` "this
token is limited to task <number>". The token is revoked when the session
ends (the task is archived, fails or is retried); a token with less than
2 hours left while its session runs is replaced by a new one, which the
agent's next call uses. A revoked or expired token answers `401`.

### CLI

`outpost events [--after ID] [--task N]` prints each event as one JSON
line until interrupted.

End-to-end: a member follows the stream, creates a task, sees its events
arrive, disconnects, the agent answers, and on reconnecting with the last
id sees exactly the events it missed. And: the agent inside the session
calls `get_task` and `send_message` through MCP with its session token,
calling another task with it answers `403`, and after the task is archived
the token answers `401`.

## Design Decisions

1. Events live in one table, written in the change's transaction; the
   stream reads from that table after the client's id and is woken by an
   in-process notifier, so live delivery and replay are the same code and
   nothing is lost between them.
2. Visibility is decided per event by functions each package registers
   (`events.RegisterVisibility(prefix, fn)`), so `10` can widen a task's
   audience without changing the stream.
3. An MCP tool dispatches its REST request through the server's own Echo
   router with the caller's `Authorization` header, so the tools and the
   API cannot drift apart in behaviour or authorization.
4. Session tokens are written into apikit's `pats` table in apikit's own
   format (`ak_pat_<8-char id>_<32-char secret>`, hex SHA-256), because
   apikit offers no Go function to issue one; a test proves apikit's
   `ValidateCredential` accepts what Outpost writes.
5. The token reaches Claude Code through `--mcp-config` with a
   `headersHelper` that prints the token from `/outpost/home/.outpost/token`
   (mode 0600), so a renewed token is used without restarting the agent;
   Codex gets `[mcp_servers.outpost]` in `$HOME/.codex/config.toml` with
   `bearer_token_env_var = "OUTPOST_TOKEN"`, set fresh on each turn.
6. MCP protocol version `2025-06-18` is answered; a client asking for
   another version is answered with this one, as the specification allows.
7. The 10-viewers figure is a capacity the stream is tested for, not a
   refusal.

## Dependencies

- `02_server_team_and_sign_in`: server, scopes, OpenAPI document, CLI.
- `03_agent_accounts_secrets_and_audit`: the audit log, the person checks.
- `04_workspaces_and_hubs`: workspace states and their changes.
- `05_task_sessions`: tasks, their transcript, messages and session runner.

## Verified External API

Read in apikit v0.6.0's source: the `pats` table's columns
(`internal/db/schema.go`), the PAT format `<prefix>_pat_<token_id>_<secret>`
with prefix `ak`, an 8-character id and a 32-character secret over
`[a-z0-9]`, and `hashSecret` as hex SHA-256 (`internal/handlers/pat.go`),
revocation by setting `revoked_at`, and
`func ValidateCredential(ctx context.Context, database *DB, rawToken string) (*AuthInfo, error)`.
Claude Code 2.1.353: `--mcp-config <configs...>` (from `claude --help`)
and the `headersHelper` setting of an MCP server (present in the CLI).

**unverified**: the MCP specification's Streamable HTTP transport and the
`2025-06-18` message shapes (from the published specification, not read
here); `headersHelper`'s exact semantics and refresh interval; Codex's
`[mcp_servers.<name>]` with `url` and `bearer_token_env_var`.

## Glossary

- **event**: one recorded change, with an id that only grows.
- **session token**: a personal access token of a task's owner, issued for
  one session and limited to that task.
- **MCP tool**: one Outpost operation offered to agents through MCP.

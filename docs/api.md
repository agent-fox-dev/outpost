# Outpost HTTP API

Outpost's HTTP API is what every client of an Outpost server talks to: the `outpost` command line, the web UI under `/ui/`, scripts, and the agents inside their own sessions. Through it a team signs in and manages its members, agent accounts and secrets, registers repositories as workspaces, runs tasks (Claude Code or Codex sessions in containers), takes work items from a plan to a landing on the default branch, answers the requests and decisions that wait on people, and follows every change on an event stream or through MCP. The machine-readable description is `api/openapi.yaml`, served at `GET /api/v1/openapi.yaml`; this page is its reference in prose, with the access rules and error messages the server applies.

## Contents

- [How the API works](#how-the-api-works)
  - [Base URL and versioning](#base-url-and-versioning)
  - [Authentication](#authentication)
  - [Roles](#roles)
  - [Requests and responses](#requests-and-responses)
  - [Errors](#errors)
  - [Pagination](#pagination)
  - [Conflicts, repeats and caching](#conflicts-repeats-and-caching)
  - [The event stream](#the-event-stream)
  - [MCP](#mcp)
  - [Routes outside /api/v1](#routes-outside-apiv1)
- [Routes at a glance](#routes-at-a-glance)
  - [Sign-in and the API document](#sign-in-and-the-api-document)
  - [Your user, API keys and tokens](#your-user-api-keys-and-tokens)
  - [Team, invites and members](#team-invites-and-members)
  - [Team keys, team secrets and the audit log](#team-keys-team-secrets-and-the-audit-log)
  - [Personal accounts and secrets](#personal-accounts-and-secrets)
  - [Workspaces](#workspaces)
  - [Tasks](#tasks)
  - [Task messages, notes and comments](#task-messages-notes-and-comments)
  - [Task check-ins and CI waits](#task-check-ins-and-ci-waits)
  - [Task services, previews and the terminal](#task-services-previews-and-the-terminal)
  - [Task access and take-over](#task-access-and-take-over)
  - [The guard](#the-guard)
  - [Work items](#work-items)
  - [Offers and spawning](#offers-and-spawning)
  - [Requests, decisions and rules](#requests-decisions-and-rules)
  - [Inbox, notifications, brief and stats](#inbox-notifications-brief-and-stats)
  - [Events and MCP](#events-and-mcp)
  - [Users (admin token)](#users-admin-token)
  - [Organizations](#organizations)
- [Reference](#reference)
  - [Sign-in and the API document](#sign-in-and-the-api-document-1)
  - [Your user, API keys and tokens](#your-user-api-keys-and-tokens-1)
  - [Team, invites and members](#team-invites-and-members-1)
  - [Team keys, team secrets and the audit log](#team-keys-team-secrets-and-the-audit-log-1)
  - [Personal accounts and secrets](#personal-accounts-and-secrets-1)
  - [Workspaces](#workspaces-1)
  - [Tasks](#tasks-1)
  - [Task messages, notes and comments](#task-messages-notes-and-comments-1)
  - [Task check-ins and CI waits](#task-check-ins-and-ci-waits-1)
  - [Task services, previews and the terminal](#task-services-previews-and-the-terminal-1)
  - [Task access and take-over](#task-access-and-take-over-1)
  - [The guard](#the-guard-1)
  - [Work items](#work-items-1)
  - [Offers and spawning](#offers-and-spawning-1)
  - [Requests, decisions and rules](#requests-decisions-and-rules-1)
  - [Inbox, notifications, brief and stats](#inbox-notifications-brief-and-stats-1)
  - [Events and MCP](#events-and-mcp-1)
  - [Users (admin token)](#users-admin-token-1)
  - [Organizations](#organizations-1)
  - [Objects](#objects)

## How the API works

### Base URL and versioning

Every route lives under `/api/v1` on the server's URL, for example `http://localhost:8080/api/v1`. The OpenAPI document's version is `1`, and no other version exists. Paths in this reference are relative to `/api/v1`. The examples use two shell variables:

```sh
OUTPOST=http://localhost:8080
KEY=<an API key or a personal access token>
```

### Authentication

Every route needs the header `Authorization: Bearer <credential>`, except `GET /openapi.yaml`, `GET /auth/providers` and `POST /auth/callback`.

```sh
curl -s "$OUTPOST/api/v1/team" -H "Authorization: Bearer $KEY"
```

There are four kinds of credential.

- The bootstrap admin token, `ak_admin_<hex>`, is printed once at the server's first start. It is the only credential the user and organization administration routes accept (`/users/...`, and `/orgs/...` except reading an organization and its members); any other credential gets 403 `only the admin token may call this endpoint`. On the team's routes it passes as an Admin. It is not a person: the personal routes refuse it with 403 `the admin token has no personal accounts or secrets`, it cannot join the team (`the admin token cannot join the team`) and it cannot answer requests or decisions (`only a person can answer`).
- An API key, `ak_<key_id>_<secret>`, comes from signing in. `POST /auth/callback` exchanges an OAuth provider's authorization code for the user and a new key, and revokes the user's earlier keys. `expires` gives the key's life in days: 0 (never), 30, 60 or 90, by default 90. An API key carries its user's whole access, and scopes do not apply to it. `POST /user/keys/{key_id}/refresh` replaces its secret.
- A personal access token (PAT), `ak_pat_<token_id>_<secret>`, is created with `POST /user/tokens` from a name, a list of permissions and `expires`; its secret is shown once. A PAT reaches a route only when it carries the scope the route's "Who" line names. Without it the route answers 403 `insufficient permissions`; the work item routes answer `this token lacks scope items:read` or `this token lacks scope items:write` instead.
- A session token is the PAT each task's session receives: a token of the task's owner with `team:read`, `tasks:read` and `tasks:drive`, valid 24 hours and renewed while the session runs. It reaches only its own task's routes (`/tasks/<n>/...`), `GET /workspaces`, `GET /workspaces/{ref}`, `GET /events?task=<n>` and `/mcp`; any other route answers 403 `this token is limited to task <n>`. A few routes take only a session token (the guard, spawning a child), and some refuse one with `a session cannot do this`.

A PAT's permissions are drawn from apikit's scopes (`users:read`, `orgs:read`, `orgs:write`, `keys:read`, `keys:manage`, `tokens:read`, `tokens:manage`, `tokens:write`) and Outpost's; any other answers 400 `unknown permission: <scope>`. Outpost's scopes open these routes:

| Scope | Opens |
|---|---|
| `team:read` | `GET /team`, `GET /team/keys`, the workspace reads, `GET /events` |
| `team:admin` | Invites, members' roles and removal, team key writes, team secrets, the audit log |
| `workspaces:admin` | The workspace writes (the caller must also be an Admin) |
| `me:manage` | Everything under `/me` except the inbox, mentions and finished items: agent accounts, secrets, the session preview, notification and brief settings |
| `tasks:read` | Task reads, `GET /decisions/{id}`, `GET /me/inbox`, `DELETE /me/mentions/{id}`, and task and notification events on the stream |
| `tasks:drive` | Task writes, answering a request, offering a task |
| `items:read` | Work item reads, `DELETE /me/done/{id}` |
| `items:write` | Work item writes, offering an item, promoting a task (with `tasks:read`) |
| `decisions:answer` | `POST /decisions/{id}/answer` |

A request without a valid credential answers 401 with one of these messages: `missing authorization header`, `invalid authorization header format`, `missing token`, `unrecognized token format`, `invalid credentials`, `credential revoked`, `credential expired`.

### Roles

A member is a user who belongs to the team; accepting an invite makes one, and so does the first sign-in with the bootstrap admin email. The team's routes answer 403 `not a member of the team` to any other user. A member's role is `admin` or `member`, and Admin routes answer 403 `forbidden` to a member who is not an Admin. The team's last Admin can be neither demoted nor removed (409 `cannot remove the last admin`). "A person" in a "Who" line means a member's own API key or PAT, never the admin token.

On a task a member is its owner, a driver or a watcher, or has no role. The owner is the member who created it. Anyone else gets the higher of their grant (`PUT /tasks/{n}/grants/{user}`) and the task's general access: `private` (the default), `team_watch` (every member watches) or `team_drive` (every member drives). A member with no role gets 404 `task not found` from every route of the task. A watcher reads the task, its transcript, messages, diff, thread, services, check-ins and events, and opens previews. A driver also sends and withdraws their own messages, sends notes and comments, stops the task, opens the terminal, reruns setup, schedules check-ins and CI waits, and takes the task over. Only the owner changes access, grants, mode and idle timeout, archives, retries, withdraws another member's message and asks requests. A watcher on a driver's route gets 403 `only a driver can do this`; a watcher or driver on the owner's route gets 403 `only the owner can change this`.

A work item belongs to its owner. Its owner or an Admin acts on it; anyone else gets 403 `only the item's owner or an Admin can do this`. Every member reads every item.

### Requests and responses

A `POST`, `PUT` or `PATCH` with a body must send `Content-Type: application/json`; any other type answers 415 `unsupported media type`. A body with `Content-Length: 0` is exempt. A body larger than the server's `max_body_size` (in `config.toml`, 1 MB by default) answers 413 `payload too large`. Outpost's own routes answer 400 `body must be a JSON object` to a body that is not a JSON object; apikit's routes (sign-in, `/user`, `/users`, `/orgs`) answer their own messages, such as `invalid request body`.

Responses are JSON (`application/json`), except `GET /openapi.yaml` (`application/yaml`) and `GET /events` (`text/event-stream`). Times are RFC 3339 in UTC; some carry milliseconds. Every response under `/api/v1` carries `Cache-Control: no-store`, except the event stream's `no-cache`. The server echoes the request's `X-Request-ID`, or sets a new one, on every response.

### Errors

Every error has the same body, whatever the route:

```json
{"error": {"code": 409, "message": "task is archived"}}
```

`code` repeats the HTTP status. `message` is the reason, in fixed wording; this reference quotes each one a route can answer, with `<placeholders>` in angle brackets for the parts that vary, such as `workspace <name> is paused`. Branch on the status, and show the message to the person. Where a route checks its input in a fixed order, its description says so, and the first check that fails answers.

A path the server does not route answers 404 `Not Found`, a method a path does not serve 405 `Method Not Allowed`, and an unexpected failure 500 `internal server error`. The MCP endpoint is the one exception to the envelope: its protocol errors are JSON-RPC errors inside a 200 answer (see [MCP](#mcp)).

```sh
curl -s -X POST "$OUTPOST/api/v1/tasks/7/archive" -H "Authorization: Bearer $KEY"
# {"error":{"code":409,"message":"task is archived"}}
```

### Pagination

Most lists answer the whole collection. Three routes page:

- `GET /team/audit` answers at most `limit` entries (1 to 500, default 100), newest first. `next_before` is the last entry's id when more remain, else null; send it as `before` for the next page.
- `GET /tasks/{n}/transcript` answers the events after the sequence number `after` (default 0), at most `limit` of them (1 to 500, default 200). `next_after` is the sequence number to continue after, null when no later event exists.
- `GET /events` resumes after an event id: see [The event stream](#the-event-stream).

```sh
curl -s "$OUTPOST/api/v1/team/audit?limit=50" -H "Authorization: Bearer $KEY"
curl -s "$OUTPOST/api/v1/team/audit?limit=50&before=812" -H "Authorization: Bearer $KEY"
```

### Conflicts, repeats and caching

The API has no idempotency keys. A call that the state of its resource does not allow answers 409, and the message names the state, such as `item is <state>` or `a turn is running; stop it first`. A refused call changes nothing. `PUT` routes replace what they name (a secret's value, a task's general access, a member's grant, a token's permissions), so repeating one is harmless. An answer counts once: a second answer to a request is 409 `request already answered`, to a decision 409 `decision already answered: <option> by <username>`. An invite is used once; a used one is 410 `invite already used`.

`GET /user`, `GET /users/{id}`, `GET /orgs/{id}` and `GET /user/keys` send an `ETag`. Sent back in `If-None-Match`, a tag that still matches answers 304 with no body.

### The event stream

`GET /events` is a stream of server-sent events: every change the caller may see, in order, as each is committed.

```sh
curl -N "$OUTPOST/api/v1/events" -H "Authorization: Bearer $KEY"
curl -N "$OUTPOST/api/v1/events?task=42" -H "Authorization: Bearer $KEY" -H "Last-Event-ID: 1830"
```

Each event is three lines and a blank line. `data` is one line of JSON, an [Event](#event):

```text
id: 1831
event: task.state
data: {"id":1831,"at":"2026-12-22T09:00:00Z","type":"task.state","task_number":42,"data":{"from":"working","to":"idle"}}
```

The event types and their `data`:

| Type | `data` | Who sees it |
|---|---|---|
| `task.created` | `{number, title, workspace: {id, name}}` | Members with a role on the task |
| `task.state` | `{from, to}` | Members with a role on the task |
| `task.transcript` | `{seq, kind, author, data}`, a [TranscriptEvent](#transcriptevent) | Members with a role on the task |
| `task.message` | `{id, state}` | Members with a role on the task |
| `task.archived` | `{number, from}` | Members with a role on the task |
| `workspace.state` | `{workspace_id, from, to, reason}` | Every member |
| `item.created` | The item, an [Item](#item) | Every member |
| `item.state` | `{number, from, to, hold, event}` | Every member |
| `item.reassigned` | `{number, owner: {id, username}}` | Every member |
| `notification.<type>` | `{id, type, title, body, link, browser}` | The notified member only |

A task's events carry `task_number`, a workspace's `workspace_id`. A PAT without `tasks:read` receives no task event and no notification event.

The stream starts after the id in the `Last-Event-ID` header, else after the query's `after`, else at the newest id issued. A stream that starts at the newest id first sends a block with only `id: <n>`, which a client stores and does not dispatch, so a stream the server closes before any event can still resume from there. `?task=<n>` keeps one task's events; it needs `tasks:read`, and a task that is not the caller's answers 404 `task not found`. An idle stream sends the comment line `: keepalive` every 15 seconds. A stream more than 1000 events behind is closed; the client reconnects with its last id.

Events are kept 7 days. Resuming from an id older than that answers 410 `event <id> is older than 7 days; reload`: the client has missed changes and must read again what it shows. An id above the newest issued answers 400 `unknown event id <id>`, and one that is not a whole number 400 `after must be an event id`.

### MCP

`POST /mcp` is an MCP server: JSON-RPC 2.0, protocol version `2025-06-18`, one request per POST and no sessions. Any valid credential may call it; each tool call runs one REST request through the server with the caller's `Authorization` header, so the route's own checks apply. `GET /mcp` and `DELETE /mcp` answer 405 `method not allowed`.

```sh
curl -s -X POST "$OUTPOST/api/v1/mcp" -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": "get_task", "arguments": {"number": 42}}}'
```

The methods are `initialize` (answers `protocolVersion`, `capabilities: {tools: {listChanged: false}}` and `serverInfo: {name: "outpost", version}`), `ping`, `tools/list` (every tool with its `name`, `description` and `inputSchema`, ordered by name) and `tools/call`. A request without an `id` is a notification and answers 202 with no body. A tool call answers `{content: [{type: "text", text}], structuredContent, isError: false}` with the REST answer's body (an empty body as `{}`), or `{content: [{type: "text", text: <the API's message>}], isError: true}` when the route refused. Protocol errors are JSON-RPC errors: -32700 `parse error`, -32600 `invalid request`, -32601 `method not found`, and -32602 `unknown tool <name>`, `missing argument <name>`, `argument <name> must be <type>`, `params must be an object` or `arguments must be an object`.

No tool answers a request or a decision: answers come from people. The tools and the routes they call:

| Tool | Arguments | Route |
|---|---|---|
| `list_workspaces` | none | `GET /workspaces` |
| `get_workspace` | `ref` | `GET /workspaces/{ref}` |
| `create_task` | `workspace`, `agent`, `model`, `prompt`, `base_branch`?, `title`? | `POST /tasks` |
| `list_tasks` | none | `GET /tasks` |
| `get_task` | `number` | `GET /tasks/{n}` |
| `read_transcript` | `number`, `after`?, `limit`? | `GET /tasks/{n}/transcript` |
| `send_message` | `number`, `text`, `mode`? | `POST /tasks/{n}/messages` |
| `withdraw_message` | `number`, `id` | `DELETE /tasks/{n}/messages/{id}` |
| `archive_task` | `number` | `POST /tasks/{n}/archive` |
| `schedule_checkin` | `number`, `note`, `at`?, `in_minutes`?, `every_minutes`?, `until`? | `POST /tasks/{n}/checkins` |
| `list_checkins` | `number` | `GET /tasks/{n}/checkins` |
| `cancel_checkin` | `number`, `id` | `DELETE /tasks/{n}/checkins/{id}` |
| `wait_for_ci` | `number`, `ref` | `POST /tasks/{n}/ci-waits` |
| `request_human` | `number`, `kind`, `question`, `options`?, `to`? | `POST /tasks/{n}/requests` |
| `spawn_task` | `number`, `brief`, `workspace`?, `agent`?, `model`?, `mode`? | `POST /tasks/{n}/spawn` |
| `create_item` | `workspace`, `kind`, `title`?, `text`?, `issue`?, `package`?, `plan`?, `plan_approval`? | `POST /items` |
| `list_items` | `state`?, `workspace`?, `mine`? | `GET /items` |
| `get_item` | `number` | `GET /items/{n}` |

Arguments marked ? are optional. An agent reaches MCP at `<session URL>/api/v1/mcp` with its session token.

### Routes outside /api/v1

A few routes sit at the server's root. They are not in the OpenAPI document.

- `GET /healthz` answers `{"status": "ok"}`. `GET /readyz` answers `{"status": "ready"}`, or 503 `{"status": "not ready"}`. `GET /version` answers `{go_version, build_time, commit, mount_point}`. None needs a credential.
- `/p/<ticket>/` serves a preview of a task's service and `/t/<ticket>` a terminal WebSocket. The tickets come from `POST /tasks/{n}/previews` and `POST /tasks/{n}/terminal`, whose sections describe them.
- `/` and `/ui` redirect (302) to `/ui/`, the web UI; `/join/<token>` redirects to `/ui/invite/<token>`. The UI's pages are not part of the API.

## Routes at a glance

One table per area. Each path links to its section in the [Reference](#reference). "Who" names the role the caller needs and, for a personal access token, the scope; see [Authentication](#authentication) and [Roles](#roles).

### Sign-in and the API document

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| GET | [`/openapi.yaml`](#get-openapiyaml) | The OpenAPI document of the API | No credential |
| GET | [`/auth/providers`](#get-authproviders) | The OAuth providers that are ready for sign-in | No credential |
| POST | [`/auth/callback`](#post-authcallback) | Complete a sign-in with an OAuth provider's authorization code | No credential |

### Your user, API keys and tokens

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| GET | [`/user`](#get-user) | The caller's user record | Signed-in user; PAT `users:read` |
| PATCH | [`/user`](#patch-user) | Update the caller's profile | Signed-in user; PAT `users:read` |
| GET | [`/user/orgs`](#get-userorgs) | The organizations the caller belongs to | Signed-in user; PAT `orgs:read` |
| GET | [`/user/keys`](#get-userkeys) | The caller's API keys | Signed-in user; PAT `keys:read` |
| DELETE | [`/user/keys/{key_id}`](#delete-userkeyskey_id) | Revoke one of the caller's API keys | Signed-in user; PAT `keys:manage` |
| POST | [`/user/keys/{key_id}/refresh`](#post-userkeyskey_idrefresh) | Replace an API key's secret | Signed-in user with an API key, not a PAT |
| POST | [`/user/tokens`](#post-usertokens) | Create a personal access token | Signed-in user; PAT `tokens:manage` |
| GET | [`/user/tokens`](#get-usertokens) | The caller's personal access tokens | Signed-in user; PAT `tokens:read` |
| GET | [`/user/tokens/{token_id}`](#get-usertokenstoken_id) | One of the caller's personal access tokens | Signed-in user; PAT `tokens:read` |
| DELETE | [`/user/tokens/{token_id}`](#delete-usertokenstoken_id) | Revoke one of the caller's personal access tokens | Signed-in user; PAT `tokens:manage` |
| PUT | [`/user/tokens/{token_id}/permissions`](#put-usertokenstoken_idpermissions) | Replace a token's permissions | Signed-in user; PAT `tokens:write` or `tokens:manage` |
| PATCH | [`/user/tokens/{token_id}/permissions`](#patch-usertokenstoken_idpermissions) | Add permissions to a token | Signed-in user; PAT `tokens:write` or `tokens:manage` |
| DELETE | [`/user/tokens/{token_id}/permissions`](#delete-usertokenstoken_idpermissions) | Remove permissions from a token | Signed-in user; PAT `tokens:write` or `tokens:manage` |

### Team, invites and members

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| GET | [`/team`](#get-team) | The team's name and its members, in the order they joined | Member; PAT `team:read` |
| POST | [`/team/invites`](#post-teaminvites) | Create an invite; the token and its link are shown once | Admin; PAT `team:admin` |
| GET | [`/team/invites`](#get-teaminvites) | The pending invites, without their tokens | Admin; PAT `team:admin` |
| DELETE | [`/team/invites/{id}`](#delete-teaminvitesid) | Revoke a pending invite | Admin; PAT `team:admin` |
| POST | [`/invites/{token}/accept`](#post-invitestokenaccept) | Join the team with an invite's token | Signed-in user who is not a member |
| PATCH | [`/team/members/{id}`](#patch-teammembersid) | Set a member's role | Admin; PAT `team:admin` |
| DELETE | [`/team/members/{id}`](#delete-teammembersid) | Remove a member, revoking every API key and token they hold | Admin; PAT `team:admin` |

### Team keys, team secrets and the audit log

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| POST | [`/team/keys`](#post-teamkeys) | Add a team API key; the credential is never shown again | Admin; PAT `team:admin` |
| GET | [`/team/keys`](#get-teamkeys) | The team's API keys, oldest first, without their credentials | Member; PAT `team:read` |
| DELETE | [`/team/keys/{id}`](#delete-teamkeysid) | Remove a team API key | Admin; PAT `team:admin` |
| GET | [`/team/secrets`](#get-teamsecrets) | The team's secrets by name, without their values | Admin; PAT `team:admin` |
| PUT | [`/team/secrets/{name}`](#put-teamsecretsname) | Set a team secret, replacing a value of that name; the value is never shown again | Admin; PAT `team:admin` |
| DELETE | [`/team/secrets/{name}`](#delete-teamsecretsname) | Delete a team secret | Admin; PAT `team:admin` |
| GET | [`/team/audit`](#get-teamaudit) | The audit log, newest first | Admin; PAT `team:admin` |

### Personal accounts and secrets

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| POST | [`/me/accounts`](#post-meaccounts) | Connect one of the caller's agent accounts; the credential is never shown again | Member, a person; PAT `me:manage` |
| GET | [`/me/accounts`](#get-meaccounts) | The caller's agent accounts, oldest first, without their credentials | Member, a person; PAT `me:manage` |
| DELETE | [`/me/accounts/{id}`](#delete-meaccountsid) | Remove one of the caller's agent accounts | Member, a person; PAT `me:manage` |
| GET | [`/me/secrets`](#get-mesecrets) | The caller's personal secrets by name, without their values | Member, a person; PAT `me:manage` |
| PUT | [`/me/secrets/{name}`](#put-mesecretsname) | Set one of the caller's personal secrets, replacing a value of that name; the value is never shown again | Member, a person; PAT `me:manage` |
| DELETE | [`/me/secrets/{name}`](#delete-mesecretsname) | Delete one of the caller's personal secrets | Member, a person; PAT `me:manage` |
| GET | [`/me/session-preview`](#get-mesession-preview) | The account a session for the agent would run on, and the secrets it would receive | Member, a person; PAT `me:manage` |

### Workspaces

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| POST | [`/workspaces`](#post-workspaces) | Register a repository on its hub as a workspace, once it passes the four checks | Admin; PAT `workspaces:admin` |
| GET | [`/workspaces`](#get-workspaces) | The workspaces, ordered by name, without their credentials | Member; PAT `team:read` |
| GET | [`/workspaces/{ref}`](#get-workspacesref) | A workspace, without its credential | Member; PAT `team:read` |
| PATCH | [`/workspaces/{ref}`](#patch-workspacesref) | Change a workspace's models, health command, health timeout, image or pause | Admin; PAT `workspaces:admin` |
| POST | [`/workspaces/{ref}/protected`](#post-workspacesrefprotected) | Protect a path of a workspace with an approver or a block | Admin; PAT `workspaces:admin` |
| DELETE | [`/workspaces/{ref}/protected`](#delete-workspacesrefprotected) | Remove the Outpost rule protecting a glob | Admin; PAT `workspaces:admin` |
| POST | [`/workspaces/{ref}/recheck`](#post-workspacesrefrecheck) | Run a workspace's four checks again and store its state | Admin; PAT `workspaces:admin` |
| GET | [`/workspaces/{ref}/issues`](#get-workspacesrefissues) | The open issues of a workspace's hub, ordered by number | Member; PAT `team:read` |

### Tasks

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| POST | [`/tasks`](#post-tasks) | Create a task and start its session | Member; PAT `tasks:drive` |
| GET | [`/tasks`](#get-tasks) | The caller's own tasks, newest first | Member; PAT `tasks:read` |
| GET | [`/tasks/{n}`](#get-tasksn) | A task | Watcher; PAT `tasks:read` |
| PATCH | [`/tasks/{n}`](#patch-tasksn) | Set the task's idle timeout and mode, or reassign it | Owner (reassign: Admin); PAT `tasks:drive` |
| GET | [`/tasks/{n}/transcript`](#get-tasksntranscript) | A page of the task's transcript | Watcher; PAT `tasks:read` |
| GET | [`/tasks/{n}/diff`](#get-tasksndiff) | Read the branch's changes | Watcher; PAT `tasks:read` |
| GET | [`/tasks/{n}/thread`](#get-tasksnthread) | List the task's notes, comments and mentions | Watcher; PAT `tasks:read` |
| POST | [`/tasks/{n}/setup`](#post-tasksnsetup) | Run the repository's .agents/setup again in the task's container | Driver; PAT `tasks:drive` |
| POST | [`/tasks/{n}/retry`](#post-tasksnretry) | Start a failed task's session again | Owner; PAT `tasks:drive` |
| POST | [`/tasks/{n}/stop`](#post-tasksnstop) | End the running turn | Driver, not a session; PAT `tasks:drive` |
| POST | [`/tasks/{n}/archive`](#post-tasksnarchive) | Archive a task | Owner; PAT `tasks:drive` |

### Task messages, notes and comments

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| POST | [`/tasks/{n}/messages`](#post-tasksnmessages) | Send a message to the task's agent | Driver; PAT `tasks:drive` |
| GET | [`/tasks/{n}/messages`](#get-tasksnmessages) | The task's queued messages, oldest first | Watcher; PAT `tasks:read` |
| DELETE | [`/tasks/{n}/messages/{id}`](#delete-tasksnmessagesid) | Withdraw a queued message | Driver (own message), owner (any); PAT `tasks:drive` |
| POST | [`/tasks/{n}/notes`](#post-tasksnnotes) | Leave a note for the task's next session | Driver, not a session; PAT `tasks:drive` |
| POST | [`/tasks/{n}/comments`](#post-tasksncomments) | Comment on a line of the task's diff | Driver, not a session; PAT `tasks:drive` |

### Task check-ins and CI waits

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| POST | [`/tasks/{n}/checkins`](#post-tasksncheckins) | Schedule a check-in | Driver or the task's session; PAT `tasks:drive` |
| GET | [`/tasks/{n}/checkins`](#get-tasksncheckins) | The task's check-ins | Watcher; PAT `tasks:read` |
| DELETE | [`/tasks/{n}/checkins/{id}`](#delete-tasksncheckinsid) | Cancel a check-in | Driver; PAT `tasks:drive` |
| POST | [`/tasks/{n}/ci-waits`](#post-tasksnci-waits) | Wait for the CI of a branch's head | Driver or the task's session; PAT `tasks:drive` |

### Task services, previews and the terminal

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| GET | [`/tasks/{n}/services`](#get-tasksnservices) | List the task's services | Watcher; PAT `tasks:read` |
| POST | [`/tasks/{n}/previews`](#post-tasksnpreviews) | Open a preview of a service's port | Watcher, not a session; PAT `tasks:drive` |
| POST | [`/tasks/{n}/terminal`](#post-tasksnterminal) | Open a terminal in the task's container | Driver, not a session; PAT `tasks:drive` |

### Task access and take-over

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| GET | [`/tasks/{n}/access`](#get-tasksnaccess) | Who may watch or drive the task | Watcher; PAT `tasks:read` |
| PUT | [`/tasks/{n}/access`](#put-tasksnaccess) | Set the task's general access | Owner, not a session; PAT `tasks:drive` |
| PUT | [`/tasks/{n}/grants/{user}`](#put-tasksngrantsuser) | Grant a member watch or drive access | Owner, not a session; PAT `tasks:drive` |
| DELETE | [`/tasks/{n}/grants/{user}`](#delete-tasksngrantsuser) | Remove a member's grant | Owner, not a session; PAT `tasks:drive` |
| POST | [`/tasks/{n}/takeover`](#post-tasksntakeover) | Take the task's branch over by hand | Driver, not a session; PAT `tasks:drive` |
| POST | [`/tasks/{n}/resume`](#post-tasksnresume) | Give a held task back to an agent | Holder, owner or driver, not a session; PAT `tasks:drive` |

### The guard

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| POST | [`/tasks/{n}/guard`](#post-tasksnguard) | Ask the guard about a tool call (outpost guard) | The task's session token |
| GET | [`/tasks/{n}/guard/{id}`](#get-tasksnguardid) | Wait for a held action's verdict | The task's session token |

### Work items

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| POST | [`/items`](#post-items) | Create a work item | Member; PAT `items:write` |
| GET | [`/items`](#get-items) | List the work items | Member; PAT `items:read` |
| GET | [`/items/{n}`](#get-itemsn) | Read a work item | Member; PAT `items:read` |
| PATCH | [`/items/{n}`](#patch-itemsn) | Reassign a work item | Member (owner: Admin only); PAT `items:write` |
| POST | [`/tasks/{n}/promote`](#post-tasksnpromote) | Make a work item of a task | Task owner; PAT `tasks:read` and `items:write` |
| POST | [`/items/{n}/plan`](#post-itemsnplan) | Start planning a work item | Item owner or Admin; PAT `items:write` |
| POST | [`/items/{n}/implement`](#post-itemsnimplement) | Start implementing a work item | Item owner or Admin; PAT `items:write` |
| POST | [`/items/{n}/pause`](#post-itemsnpause) | Pause a work item | Item owner or Admin; PAT `items:write` |
| POST | [`/items/{n}/resume`](#post-itemsnresume) | Resume a paused work item | Item owner or Admin; PAT `items:write` |
| POST | [`/items/{n}/abandon`](#post-itemsnabandon) | Abandon a work item | Item owner or Admin; PAT `items:write` |
| POST | [`/items/{n}/give-back`](#post-itemsngive-back) | Give a taken-over work item back to Outpost | Item owner or Admin; PAT `items:write` |
| POST | [`/items/{n}/takeover`](#post-itemsntakeover) | Take a work item over | Item owner or Admin; PAT `items:write` |
| POST | [`/items/{n}/notes`](#post-itemsnnotes) | Leave a note for the item's next session | Member, a person; PAT `items:write` |
| GET | [`/items/{n}/thread`](#get-itemsnthread) | Read the item's thread | Member; PAT `items:read` |
| GET | [`/items/{n}/versions`](#get-itemsnversions) | List the item's versions | Member; PAT `items:read` |
| POST | [`/items/{n}/land`](#post-itemsnland) | Land the item now | Item owner or Admin; PAT `items:write` |
| GET | [`/items/{n}/lands`](#get-itemsnlands) | List the item's land attempts | Member; PAT `items:read` |

### Offers and spawning

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| POST | [`/tasks/{n}/offer`](#post-tasksnoffer) | Offer a task to another member | Task owner, not a session; PAT `tasks:drive` |
| POST | [`/items/{n}/offer`](#post-itemsnoffer) | Offer an item to another member | Item owner; PAT `items:write` |
| POST | [`/offers/{id}/withdraw`](#post-offersidwithdraw) | Withdraw an open offer | The offer's maker; PAT `tasks:drive` or `items:write` |
| POST | [`/tasks/{n}/spawn`](#post-tasksnspawn) | Spawn a child of a task from its pushed head | The task's session token |

### Requests, decisions and rules

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| POST | [`/tasks/{n}/requests`](#post-tasksnrequests) | Ask a person (request_human) | Owner or the task's session; PAT `tasks:drive` |
| POST | [`/requests/{id}/answer`](#post-requestsidanswer) | Answer a request | Addressee, a person; PAT `tasks:drive` |
| GET | [`/decisions/{id}`](#get-decisionsid) | Show a decision | Addressee or task owner; PAT `tasks:read` |
| POST | [`/decisions/{id}/answer`](#post-decisionsidanswer) | Answer a decision | Addressee, a person; PAT `decisions:answer` |
| GET | [`/rules/{id}`](#get-rulesid) | Read a rule | Member |
| POST | [`/rules/{id}/land`](#post-rulesidland) | Land an approved rule again | The rule's author |

### Inbox, notifications, brief and stats

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| GET | [`/me/inbox`](#get-meinbox) | What waits for the caller, and what the caller waits for | Member, a person; PAT `tasks:read` |
| DELETE | [`/me/mentions/{id}`](#delete-mementionsid) | Remove a mention from the caller's inbox | Member, a person; PAT `tasks:read` |
| DELETE | [`/me/done/{id}`](#delete-medoneid) | Remove a finished item from the caller's inbox | Member, a person; PAT `items:read` |
| GET | [`/me/notifications`](#get-menotifications) | The caller's notification settings | Member, a person; PAT `me:manage` |
| PATCH | [`/me/notifications`](#patch-menotifications) | Change the caller's notification settings | Member, a person; PAT `me:manage` |
| GET | [`/me/brief/settings`](#get-mebriefsettings) | The caller's daily brief settings | Member, a person; PAT `me:manage` |
| PATCH | [`/me/brief`](#patch-mebrief) | Set the caller's daily brief | Member, a person; PAT `me:manage` |
| GET | [`/me/brief`](#get-mebrief) | The caller's brief now, over the 24 hours before | Member, a person; PAT `me:manage` |
| GET | [`/stats`](#get-stats) | The team's numbers over the last days | Member |

### Events and MCP

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| GET | [`/events`](#get-events) | The stream of the changes the caller may see | Member; PAT `team:read` (`tasks:read` for task events) |
| POST | [`/mcp`](#post-mcp) | The MCP server: one JSON-RPC 2.0 request per POST | Any valid credential |
| GET | [`/mcp`](#get-mcp) | Not served; MCP is POST only | Not served |
| DELETE | [`/mcp`](#delete-mcp) | Not served; MCP is POST only | Not served |

### Users (admin token)

These are apikit's user administration routes. Only the bootstrap admin token may call them.

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| POST | [`/users`](#post-users) | Create a user | Admin token |
| GET | [`/users`](#get-users) | Every user | Admin token |
| GET | [`/users/{id}`](#get-usersid) | One user | Admin token |
| PATCH | [`/users/{id}`](#patch-usersid) | Update a user's profile | Admin token |
| DELETE | [`/users/{id}`](#delete-usersid) | Delete a user | Admin token |
| POST | [`/users/{id}/promote`](#post-usersidpromote) | Give a user apikit's admin role | Admin token |
| POST | [`/users/{id}/demote`](#post-usersiddemote) | Give a user apikit's user role | Admin token |
| POST | [`/users/{id}/block`](#post-usersidblock) | Block a user | Admin token |
| POST | [`/users/{id}/unblock`](#post-usersidunblock) | Unblock a user | Admin token |
| GET | [`/users/{id}/keys`](#get-usersidkeys) | A user's API keys | Admin token |
| DELETE | [`/users/{id}/keys/{key_id}`](#delete-usersidkeyskey_id) | Revoke a user's API key | Admin token |
| GET | [`/users/{id}/tokens`](#get-usersidtokens) | A user's personal access tokens | Admin token |
| POST | [`/users/{id}/tokens`](#post-usersidtokens) | Create a personal access token for a user | Admin token |
| DELETE | [`/users/{id}/tokens/{token_id}`](#delete-usersidtokenstoken_id) | Revoke a user's personal access token | Admin token |

### Organizations

Outpost's team is an apikit organization. Reading an organization and its members is open to its members; every other route is the admin token's.

| Method | Path | Purpose | Who may call it |
|---|---|---|---|
| POST | [`/orgs`](#post-orgs) | Create an organization | Admin token |
| GET | [`/orgs`](#get-orgs) | Every organization | Admin token |
| GET | [`/orgs/{id}`](#get-orgsid) | One organization, to its members | Organization member; PAT `orgs:read` |
| PATCH | [`/orgs/{id}`](#patch-orgsid) | Update an organization | Admin token |
| DELETE | [`/orgs/{id}`](#delete-orgsid) | Delete an organization | Admin token |
| POST | [`/orgs/{id}/block`](#post-orgsidblock) | Block an organization | Admin token |
| POST | [`/orgs/{id}/unblock`](#post-orgsidunblock) | Unblock an organization | Admin token |
| GET | [`/orgs/{id}/members`](#get-orgsidmembers) | An organization's members, to its members | Organization member; PAT `orgs:read` |
| PUT | [`/orgs/{id}/members/{user_id}`](#put-orgsidmembersuser_id) | Add a user to an organization | Admin token |
| DELETE | [`/orgs/{id}/members/{user_id}`](#delete-orgsidmembersuser_id) | Remove a user from an organization | Admin token |

## Reference

Each route: what it does, who may call it, its parameters, its body, its success answer and its errors. Paths are relative to `/api/v1`.

### Sign-in and the API document

Overview: [Sign-in and the API document](#sign-in-and-the-api-document).

#### `GET /openapi.yaml`

The OpenAPI document of the API.

**Who:** No credential.

**200**: The OpenAPI document (`application/yaml`).

#### `GET /auth/providers`

The OAuth providers that are ready for sign-in.

**Who:** No credential.

**200**: The providers: an array of [Provider](#provider) (`application/json`).

#### `POST /auth/callback`

Complete a sign-in with an OAuth provider's authorization code.

**Who:** No credential.

Exchanges the code with the named provider and returns the user and a new API key, revoking the user's earlier keys. A provider the configuration does not name answers 404 "unknown provider: <name>". The first user whose email equals the bootstrap admin email joins the team as an Admin. The body is checked before the provider is called.

**Body** (`application/json`, required, [SignInRequest](#signinrequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `provider` | string | yes | A provider's name, as `GET /auth/providers` lists it. |
| `code` | string | yes | The authorization code the provider returned. |
| `redirect_uri` | string | yes | The redirect URI the authorization used. |
| `expires` | integer | no | Days until the API key expires; 0 never. Default 90; one of `0`, `30`, `60`, `90`. |

**200**: The user and a new API key: [SignInResponse](#signinresponse) (`application/json`).

Example:

```sh
curl -s -X POST "$OUTPOST/api/v1/auth/callback" -H 'Content-Type: application/json' \
  -d '{"provider": "github", "code": "<code>", "redirect_uri": "<redirect_uri>", "expires": 30}'
```

| Status | When |
|---|---|
| 400 | `provider is required`, `code is required`, `redirect_uri is required`, `expires must be 0, 30, 60, or 90`, `redirect_uri is not allowed` |
| 401 | `authorization code exchange failed` |
| 404 | `unknown provider: <name>` |
| 502 | `email not verified by provider`, `failed to retrieve user info from provider`, `provider returned empty user id` |
| 503 | `provider unavailable: <name>` |
| 403 | `user is blocked` (not in the OpenAPI document) |
| 409 | `user already exists` (not in the OpenAPI document) |

### Your user, API keys and tokens

Overview: [Your user, API keys and tokens](#your-user-api-keys-and-tokens).

#### `GET /user`

The caller's user record.

**Who:** Signed-in user; PAT `users:read`.

Sends an `ETag`; a matching `If-None-Match` answers 304 with no body.

**200**: A user: [User](#user) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `insufficient permissions` (a PAT without `users:read`) |

#### `PATCH /user`

Update the caller's profile.

**Who:** Signed-in user; PAT `users:read`.

The OpenAPI document lists a 304 here; the server answers 304 only to a conditional read (see [Conflicts, repeats and caching](#conflicts-repeats-and-caching)).

**Body** (`application/json`, required, [UpdateUserRequest](#updateuserrequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `full_name` | string or null | no |  |

**200**: A user: [User](#user) (`application/json`).

**304**: Nothing changed, no body.

| Status | When |
|---|---|
| 400 | The request is malformed. |
| 401 | No valid credential. |
| 403 | `insufficient permissions` (a PAT without `users:read`) |

#### `GET /user/orgs`

The organizations the caller belongs to.

**Who:** Signed-in user; PAT `orgs:read`.

**200**: Organizations: an array of [Org](#org) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `insufficient permissions` (a PAT without `orgs:read`) |

#### `GET /user/keys`

The caller's API keys.

**Who:** Signed-in user; PAT `keys:read`.

Sends an `ETag`; a matching `If-None-Match` answers 304 with no body.

**200**: The keys, without their secrets: an array of [KeyMeta](#keymeta) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `insufficient permissions` (a PAT without `keys:read`) |

#### `DELETE /user/keys/{key_id}`

Revoke one of the caller's API keys.

**Who:** Signed-in user; PAT `keys:manage`.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `key_id` | path | string | yes |  |

**200**: The revoked key (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `key_id` | string |  |
| `revoked_at` | string |  |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `insufficient permissions` (a PAT without `keys:manage`) |
| 404 | `key not found` |

#### `POST /user/keys/{key_id}/refresh`

Replace an API key's secret.

**Who:** Signed-in user with an API key, not a PAT.

The OpenAPI document lists a 304 here; the server answers 304 only to a conditional read (see [Conflicts, repeats and caching](#conflicts-repeats-and-caching)).

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `key_id` | path | string | yes |  |

**200**: The new key: [APIKey](#apikey) (`application/json`).

**304**: Nothing changed, no body.

| Status | When |
|---|---|
| 401 | `API key authentication required`, No valid credential. |
| 403 | The credential, its scopes or the caller's role do not allow the call: see [Authentication](#authentication). |
| 404 | `key not found` |

#### `POST /user/tokens`

Create a personal access token.

**Who:** Signed-in user; PAT `tokens:manage`.

Permissions are drawn from apikit's (users:read, orgs:read, orgs:write, keys:read, keys:manage, tokens:read, tokens:manage, tokens:write) and Outpost's (tasks:read, tasks:drive, items:read, items:write, decisions:answer, workspaces:admin, team:admin, team:read, me:manage); any other answers 400 "unknown permission: <scope>".

**Body** (`application/json`, required, [CreateTokenRequest](#createtokenrequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `name` | string | yes | The token's name. |
| `permissions` | array of string | yes | Scope names, from the list under [Authentication](#authentication). |
| `expires` | integer | no | Days until the token expires. One of `0`, `30`, `60`, `90`. |

**201**: The token, shown once: [CreatedToken](#createdtoken) (`application/json`).

| Status | When |
|---|---|
| 400 | `unknown permission: <scope>` |
| 401 | No valid credential. |
| 403 | `insufficient permissions` (a PAT without `tokens:manage`) |

#### `GET /user/tokens`

The caller's personal access tokens.

**Who:** Signed-in user; PAT `tokens:read`.

**200**: Personal access tokens, without their secrets: an array of [Token](#token) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `insufficient permissions` (a PAT without `tokens:read`) |

#### `GET /user/tokens/{token_id}`

One of the caller's personal access tokens.

**Who:** Signed-in user; PAT `tokens:read`.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `token_id` | path | string | yes |  |

**200**: A personal access token, without its secret: [Token](#token) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `insufficient permissions` (a PAT without `tokens:read`) |
| 404 | `token not found` |

#### `DELETE /user/tokens/{token_id}`

Revoke one of the caller's personal access tokens.

**Who:** Signed-in user; PAT `tokens:manage`.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `token_id` | path | string | yes |  |

**200**: A personal access token, without its secret: [Token](#token) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `insufficient permissions` (a PAT without `tokens:manage`) |
| 404 | `token not found` |

#### `PUT /user/tokens/{token_id}/permissions`

Replace a token's permissions.

**Who:** Signed-in user; PAT `tokens:write` or `tokens:manage`.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `token_id` | path | string | yes |  |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `permissions` | array of string | yes | Scope names. |

**200**: A personal access token, without its secret: [Token](#token) (`application/json`).

| Status | When |
|---|---|
| 400 | `invalid request body`, `permissions are required` |
| 401 | No valid credential. |
| 403 | `insufficient permissions` (a PAT without `tokens:write` or `tokens:manage`) |
| 404 | `token not found` |

#### `PATCH /user/tokens/{token_id}/permissions`

Add permissions to a token.

**Who:** Signed-in user; PAT `tokens:write` or `tokens:manage`.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `token_id` | path | string | yes |  |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `permissions` | array of string | yes | Scope names. |

**200**: A personal access token, without its secret: [Token](#token) (`application/json`).

| Status | When |
|---|---|
| 400 | `invalid request body`, `permissions are required` |
| 401 | No valid credential. |
| 403 | `insufficient permissions` (a PAT without `tokens:write` or `tokens:manage`) |
| 404 | `token not found` |

#### `DELETE /user/tokens/{token_id}/permissions`

Remove permissions from a token.

**Who:** Signed-in user; PAT `tokens:write` or `tokens:manage`.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `token_id` | path | string | yes |  |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `permissions` | array of string | yes | Scope names. |

**200**: A personal access token, without its secret: [Token](#token) (`application/json`).

| Status | When |
|---|---|
| 400 | `invalid request body`, `permissions are required` |
| 401 | No valid credential. |
| 403 | `insufficient permissions` (a PAT without `tokens:write` or `tokens:manage`) |
| 404 | `token not found` |

### Team, invites and members

Overview: [Team, invites and members](#team-invites-and-members).

#### `GET /team`

The team's name and its members, in the order they joined.

**Who:** Member; PAT `team:read`.

**200**: The team: [Team](#team) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `team:read`) |

#### `POST /team/invites`

Create an invite; the token and its link are shown once.

**Who:** Admin; PAT `team:admin`.

**Body** (`application/json`, optional, [CreateInviteRequest](#createinviterequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `role` | string | no | The role the invite gives. One of `member`, `admin`; default `member`. |
| `expires_days` | integer | no | 1 to 30; default `7`. |

**201**: The invite, with its token and link: [CreatedInvite](#createdinvite) (`application/json`).

| Status | When |
|---|---|
| 400 | The request is malformed. |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `team:admin`) |

#### `GET /team/invites`

The pending invites, without their tokens.

**Who:** Admin; PAT `team:admin`.

**200**: The pending invites: an array of [PendingInvite](#pendinginvite) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `team:admin`) |

#### `DELETE /team/invites/{id}`

Revoke a pending invite.

**Who:** Admin; PAT `team:admin`.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**204**: Revoked, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `team:admin`) |
| 404 | `invite not found` |
| 409 | `invite is not pending` |

#### `POST /invites/{token}/accept`

Join the team with an invite's token.

**Who:** Signed-in user who is not a member.

Open to any signed-in user who is not a member. Refuses, in order: 403 for the admin token, 404 for an unknown token, 410 "invite revoked", "invite already used", "invite expired", then 409 "already a member of the team".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `token` | path | string | yes |  |

**200**: The team joined and the role: [AcceptedInvite](#acceptedinvite) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `the admin token cannot join the team` |
| 404 | `invite not found` |
| 409 | `already a member of the team` |
| 410 | `invite revoked`, `invite already used`, `invite expired` |

#### `PATCH /team/members/{id}`

Set a member's role.

**Who:** Admin; PAT `team:admin`.

Demoting the team's last Admin answers 409 "cannot remove the last admin".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**Body** (`application/json`, required, [SetRoleRequest](#setrolerequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `role` | string | yes | The member's new team role. One of `admin`, `member`. |

**200**: The member with the new role: [Member](#member) (`application/json`).

| Status | When |
|---|---|
| 400 | `body must be a JSON object`, `role must be admin or member` |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `team:admin`) |
| 404 | `member not found` |
| 409 | `cannot remove the last admin` |

#### `DELETE /team/members/{id}`

Remove a member, revoking every API key and token they hold.

**Who:** Admin; PAT `team:admin`.

Removing the team's last Admin answers 409 "cannot remove the last admin".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**204**: Removed, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `team:admin`) |
| 404 | `member not found` |
| 409 | `cannot remove the last admin` |

### Team keys, team secrets and the audit log

Overview: [Team keys, team secrets and the audit log](#team-keys-team-secrets-and-the-audit-log).

#### `POST /team/keys`

Add a team API key; the credential is never shown again.

**Who:** Admin; PAT `team:admin`.

The kind is `api_key` or left out; `subscription` answers 400 "team keys are API keys; a subscription belongs to its owner". The body's fields are checked in order (a JSON object, agent, kind, name, credential) and the first that fails is named.

**Body** (`application/json`, required, [AddTeamKeyRequest](#addteamkeyrequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `agent` | string | yes | One of `claude-code`, `codex`. |
| `kind` | string | no | Only `api_key`. |
| `name` | string | yes | 1 to 64 characters (Unicode code points). |
| `credential` | string | yes | 1 to 16384 bytes. |

**201**: The team key, without its credential: [Account](#account) (`application/json`).

| Status | When |
|---|---|
| 400 | `team keys are API keys; a subscription belongs to its owner`, `body must be a JSON object`, `agent must be claude-code or codex`, `name must be 1 to 64 characters`, `credential must be 1 to 16384 bytes` |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `team:admin`) |

#### `GET /team/keys`

The team's API keys, oldest first, without their credentials.

**Who:** Member; PAT `team:read`.

**200**: The team keys (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `keys` | array of [Account](#account) |  |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `team:read`) |

#### `DELETE /team/keys/{id}`

Remove a team API key.

**Who:** Admin; PAT `team:admin`.

An id that is not a team key, a member's account included, answers 404 "team key not found".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**204**: Removed, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `team:admin`) |
| 404 | `team key not found` |

#### `GET /team/secrets`

The team's secrets by name, without their values.

**Who:** Admin; PAT `team:admin`.

**200**: The team secrets: [TeamSecretList](#teamsecretlist) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `team:admin`) |

#### `PUT /team/secrets/{name}`

Set a team secret, replacing a value of that name; the value is never shown again.

**Who:** Admin; PAT `team:admin`.

Every member's session in a workspace receives the team's secrets whose workspaces are none or name that workspace, a member's personal secret of the same name winning. The name is checked first (400 "name must match ^[A-Z_][A-Z0-9_]{0,63}$"), then the body (400 "body must be a JSON object", then "value must be 1 to 65536 bytes", then "workspaces must be a list of workspace ids or names"); a workspace that is not registered answers 400 "unknown workspace <ref>" and stores nothing. A body without workspaces keeps the secret's stored list (none for a new secret); [] makes it every workspace's.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `name` | path | string | yes | Matches `^[A-Z_][A-Z0-9_]{0,63}$`. |

**Body** (`application/json`, required, [SetTeamSecretRequest](#setteamsecretrequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `value` | string | yes | 1 to 65536 bytes. |
| `workspaces` | array of string | no | The workspaces, by id or name, whose sessions receive the secret; stored as their ids. Left out, the stored list is kept; [] gives it to every workspace. |

**204**: Stored, no body.

| Status | When |
|---|---|
| 400 | `name must match ^[A-Z_][A-Z0-9_]{0,63}$`, `body must be a JSON object`, `value must be 1 to 65536 bytes`, `workspaces must be a list of workspace ids or names`, `unknown workspace <ref>` |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `team:admin`) |

#### `DELETE /team/secrets/{name}`

Delete a team secret.

**Who:** Admin; PAT `team:admin`.

A name the team holds no secret of answers 404 "secret not found".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `name` | path | string | yes | Matches `^[A-Z_][A-Z0-9_]{0,63}$`. |

**204**: Deleted, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `team:admin`) |
| 404 | `secret not found` |

#### `GET /team/audit`

The audit log, newest first.

**Who:** Admin; PAT `team:admin`.

Every change to the team's invites, members' roles and membership, team keys and secrets has one entry, written in the change's own transaction; a refused change, or a role set to what it was, has none. Entries are kept for 365 days. An entry's details never hold a secret or credential value. Each filter given narrows the entries; `since` and `until` are inclusive. The answer holds at most `limit` entries; `next_before` is the last entry's id when more remain, to be sent as `before` for the next page, else null.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `action` | query | string | no | Only entries of this action; one of `invite.create`, `invite.revoke`, `invite.accept`, `member.role`, `member.remove`, `team_key.add`, `team_key.remove`, `secret.set`, `secret.delete`, `workspace.accept_weak_policy`. |
| `actor` | query | string | no | Only entries whose actor has this user id. |
| `since` | query | string | no | Only entries at or after this time (RFC 3339); otherwise 400 "since must be an RFC 3339 time". |
| `until` | query | string | no | Only entries at or before this time (RFC 3339); otherwise 400 "until must be an RFC 3339 time". |
| `before` | query | integer | no | Only entries whose id is lower than this one; otherwise 400 "before must be an entry id"; at least 1. |
| `limit` | query | integer | no | At most this many entries, 1 to 500; otherwise 400 "limit must be 1 to 500"; default `100`. |

**200**: The entries, newest first: [AuditPage](#auditpage) (`application/json`).

A page that has more entries after it:

```json
{
  "entries": [
    {"id": 812, "at": "2026-12-22T09:00:00.000Z", "actor": {"kind": "member", "id": "<user id>"},
     "action": "member.role", "subject": {"kind": "member", "id": "<user id>"}, "details": {"from": "member", "to": "admin"}}
  ],
  "next_before": 812
}
```

| Status | When |
|---|---|
| 400 | `since must be an RFC 3339 time`, `until must be an RFC 3339 time`, `before must be an entry id`, `limit must be 1 to 500` |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `team:admin`) |

### Personal accounts and secrets

Overview: [Personal accounts and secrets](#personal-accounts-and-secrets).

#### `POST /me/accounts`

Connect one of the caller's agent accounts; the credential is never shown again.

**Who:** Member, a person; PAT `me:manage`.

A member's own credential; the admin token answers 403 "the admin token has no personal accounts or secrets", and a personal access token needs `me:manage`. The body's fields are checked in order (a JSON object, agent, kind, name, credential) and the first that fails is named.

**Body** (`application/json`, required, [ConnectAccountRequest](#connectaccountrequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `agent` | string | yes | One of `claude-code`, `codex`. |
| `kind` | string | yes | One of `subscription`, `api_key`. |
| `name` | string | yes | 1 to 64 characters (Unicode code points). |
| `credential` | string | yes | 1 to 16384 bytes. |

**201**: The account, without its credential: [Account](#account) (`application/json`).

| Status | When |
|---|---|
| 400 | `body must be a JSON object`, `agent must be claude-code or codex`, `kind must be subscription or api_key`, `name must be 1 to 64 characters`, `credential must be 1 to 16384 bytes` |
| 401 | No valid credential. |
| 403 | `the admin token has no personal accounts or secrets`, `not a member of the team`, `insufficient permissions` (a PAT without `me:manage`) |

#### `GET /me/accounts`

The caller's agent accounts, oldest first, without their credentials.

**Who:** Member, a person; PAT `me:manage`.

**200**: The caller's accounts (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `accounts` | array of [Account](#account) |  |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `me:manage`), `the admin token has no personal accounts or secrets` |

#### `DELETE /me/accounts/{id}`

Remove one of the caller's agent accounts.

**Who:** Member, a person; PAT `me:manage`.

An id that is not the caller's own account, a team key's included, answers 404 "account not found".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**204**: Removed, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `me:manage`), `the admin token has no personal accounts or secrets` |
| 404 | `account not found` |

#### `GET /me/secrets`

The caller's personal secrets by name, without their values.

**Who:** Member, a person; PAT `me:manage`.

**200**: The caller's secrets: [SecretList](#secretlist) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `me:manage`), `the admin token has no personal accounts or secrets` |

#### `PUT /me/secrets/{name}`

Set one of the caller's personal secrets, replacing a value of that name; the value is never shown again.

**Who:** Member, a person; PAT `me:manage`.

A member's own credential; the admin token answers 403 "the admin token has no personal accounts or secrets", and a personal access token needs `me:manage`. The name is checked first (400 "name must match ^[A-Z_][A-Z0-9_]{0,63}$"), then the body (400 "body must be a JSON object", then "value must be 1 to 65536 bytes").

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `name` | path | string | yes | Matches `^[A-Z_][A-Z0-9_]{0,63}$`. |

**Body** (`application/json`, required, [SetSecretRequest](#setsecretrequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `value` | string | yes | 1 to 65536 bytes. |

**204**: Stored, no body.

| Status | When |
|---|---|
| 400 | `name must match ^[A-Z_][A-Z0-9_]{0,63}$`, `body must be a JSON object`, `value must be 1 to 65536 bytes` |
| 401 | No valid credential. |
| 403 | `the admin token has no personal accounts or secrets`, `not a member of the team`, `insufficient permissions` (a PAT without `me:manage`) |

#### `DELETE /me/secrets/{name}`

Delete one of the caller's personal secrets.

**Who:** Member, a person; PAT `me:manage`.

A name the caller holds no secret of, another member's included, answers 404 "secret not found".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `name` | path | string | yes | Matches `^[A-Z_][A-Z0-9_]{0,63}$`. |

**204**: Deleted, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `me:manage`), `the admin token has no personal accounts or secrets` |
| 404 | `secret not found` |

#### `GET /me/session-preview`

The account a session for the agent would run on, and the secrets it would receive.

**Who:** Member, a person; PAT `me:manage`.

The caller's own account for the agent (a subscription before an API key, within a kind the one connected last), else the team's key for the agent added first. With neither, 409 "connect an account for <agent>". The secrets are those a session in the workspace would receive; without a workspace, a session in no workspace, which receives no team secret limited to some workspaces. A workspace that is not registered answers 404 "workspace not found". Shows names only, never a credential or a value, and records nothing.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `agent` | query | string | yes | One of `claude-code`, `codex`. |
| `workspace` | query | string | no | A workspace's id, else its name. |

**200**: The preview: [SessionPreview](#sessionpreview) (`application/json`).

| Status | When |
|---|---|
| 400 | The request is malformed. |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `me:manage`), `the admin token has no personal accounts or secrets` |
| 404 | `workspace not found` |
| 409 | `connect an account for <agent>` |

### Workspaces

Overview: [Workspaces](#workspaces).

#### `POST /workspaces`

Register a repository on its hub as a workspace, once it passes the four checks.

**Who:** Admin; PAT `workspaces:admin`.

The body's fields are checked in order (a JSON object, name, hub, repo, default_branch, health_command, health_timeout_s, image, hub_url, credential, credential_user, protected, adopt_policy, accept_weak_policy, models) and the first that fails is answered 400, then a name already registered 409 "workspace <name> exists", all before the hub or the container engine is called. Then the checks run in order and the first that fails answers 400 "check <name> failed: <reason>": `reachable` (the credential reads the repository), `default_branch` (the branch exists and follows origin), `health` (the health command, run with `sh -c` in a container from the image on a fresh clone of the default branch, without the credential, exits 0 within health_timeout_s) and `policy` (on Parley the policy's default and every rule that does not block require outpost-gate, outpost-review and outpost-release, which `adopt_policy` writes there first; on GitHub a branch protection lacking them stores the workspace for tasks only, unless `accept_weak_policy`, which is audited; plain Git's policy is Outpost's own). A hub that does not answer within 10 seconds answers 503 "hub <name> unreachable: <reason>", a container engine that does not answer 503 "container engine unreachable: <reason>"; nothing is stored then, nor when a check fails. The credential is stored encrypted and never shown. A glob given twice in `protected` answers 409 "protected[<i>]: glob <glob> is already protected". Once the checks pass, each protected rule is written into a Parley hub's policy as `outpost-<rule id>`; a rule the hub refuses answers 502 "hub answered <status>: <message>" (503 when the hub does not answer), stores nothing and removes the rules already written (an adopted policy is kept). `warnings` holds "every change lands without a person: no path is protected" when the workspace has no protected path, and nothing otherwise.

**Body** (`application/json`, required, [RegisterWorkspaceRequest](#registerworkspacerequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `name` | string | yes | Matches `^[a-z0-9][a-z0-9-]{0,62}$`. |
| `hub` | string | yes | One of `parley`, `github`, `gitlab`, `git`. |
| `repo` | string | yes | A Parley workspace slug, a GitHub owner/name, a GitLab project path (group/sub/project), or a Git clone URL. |
| `hub_url` | string | no | Parley's base URL, required for parley; GitHub's API base URL, https://api.github.com when left out; GitLab's API base URL, https://gitlab.com/api/v4 when left out, from which the clone URL is derived (the URL without /api/v4, plus /<repo>.git; a project whose http_url_to_repo differs is refused with 400 "GitLab clone URL <http_url_to_repo> differs from <derived>; set hub_url to the instance's /api/v4"); refused for git with 400 "hub_url applies to parley, github and gitlab". |
| `default_branch` | string | yes |  |
| `health_command` | string | yes | Run with sh -c on a clone of the default branch. |
| `health_timeout_s` | integer | no | 1 to 3600; default `600`. |
| `image` | string | yes | An OCI image holding git and sh. |
| `credential` | string | no | The hub's token, required for parley, github and gitlab (a GitLab personal, project or group access token, sent in PRIVATE-TOKEN and to git as Basic oauth2:<token>), optional for git; never shown again. |
| `credential_user` | string | no | The user name of a Git credential sent as HTTP Basic; refused for parley, github and gitlab; default `git`. |
| `protected` | array of [ProtectRule](#protectrule) | no |  |
| `adopt_policy` | boolean | no | Parley only; writes Outpost's checks into the policy's default and every rule that does not block. |
| `accept_weak_policy` | boolean | no | GitHub and GitLab only (else 400 "accept_weak_policy applies to github and gitlab"); allows work items although the hub's policy lacks Outpost's checks, and is audited. GitLab's policy is always weak: its work items need it, and a project that does not merge with merge commits allows none even with it. |
| `models` | [Models](#models) | no |  |

**201**: The workspace, without its credential: [Workspace](#workspace) (`application/json`).

| Status | When |
|---|---|
| 400 | `check <name> failed: <reason>`, `GitLab clone URL <http_url_to_repo> differs from <derived>; set hub_url to the instance's /api/v4`, `hub_url applies to parley, github and gitlab`, `give either approver or block`, `approver must be a member`, `glob is required`, `glob <glob> is not a valid pattern`, `accept_weak_policy applies to github and gitlab`, a field that fails its check; a `protected` rule's refusal is prefixed `protected[<i>]: ` |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `workspaces:admin`) |
| 409 | `workspace <name> exists`, `protected[<i>]: glob <glob> is already protected` |
| 502 | `hub answered <status>: <message>` |
| 503 | `hub <name> unreachable: <reason>`, `container engine unreachable: <reason>` |

#### `GET /workspaces`

The workspaces, ordered by name, without their credentials.

**Who:** Member; PAT `team:read`.

The hubs are not called.

**200**: The workspaces (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `workspaces` | array of [Workspace](#workspace) |  |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `team:read`) |

#### `GET /workspaces/{ref}`

A workspace, without its credential.

**Who:** Member; PAT `team:read`.

A reference that names no workspace, by id or by name, answers 404 "workspace not found". The hub is not called.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `ref` | path | string | yes | A workspace's id, else its name. |

**200**: The workspace: [Workspace](#workspace) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `team:read`) |
| 404 | `workspace not found` |

#### `PATCH /workspaces/{ref}`

Change a workspace's models, health command, health timeout, image or pause.

**Who:** Admin; PAT `workspaces:admin`.

Each field the body gives (not null) is checked, in the order models, health_command, health_timeout_s, image, paused, and the first that fails answers 400 and changes nothing: "unknown role <role>", "models.<role>.model must be 1 to 128 characters", "models.<role>.provider must be 1 to 64 characters", "health_command is required", "health_timeout_s must be 1 to 3600", "image is required", "paused must be true or false". Models are merged role by role, and a role set to null is removed. A reference that names no workspace answers 404 "workspace not found". Neither the hub nor the container engine is called.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `ref` | path | string | yes | A workspace's id, else its name. |

**Body** (`application/json`, required, [ChangeWorkspaceRequest](#changeworkspacerequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `models` | object | no | Merged role by role; a role set to null is removed. |
| `models.planner` | [Model](#model) or null | no |  |
| `models.implementer` | [Model](#model) or null | no |  |
| `models.reviewer` | [Model](#model) or null | no |  |
| `health_command` | string | no | At least 1 character. |
| `health_timeout_s` | integer | no | 1 to 3600. |
| `image` | string | no | At least 1 character. |
| `paused` | boolean | no |  |
| `allowed_hosts` | array of string | no | Hosts the workspace's tasks may reach beyond the defaults: host names, or *.domain for every host under domain; at most 100 entries. |

**200**: The workspace: [Workspace](#workspace) (`application/json`).

| Status | When |
|---|---|
| 400 | `unknown role <role>`, `models.<role>.model must be 1 to 128 characters`, `models.<role>.provider must be 1 to 64 characters`, `health_command is required`, `health_timeout_s must be 1 to 3600`, `image is required`, `paused must be true or false`, `allowed_hosts must be a list of host names`, `at most 100 allowed hosts`, `allowed host <host> must be a host name or *.domain` |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `workspaces:admin`) |
| 404 | `workspace not found` |

#### `POST /workspaces/{ref}/protected`

Protect a path of a workspace with an approver or a block.

**Who:** Admin; PAT `workspaces:admin`.

The rule is checked as in a registration: 400 "give either approver or block", "approver must be a member", "glob is required" or "glob <glob> is not a valid pattern"; a glob an Outpost rule of the workspace protects already answers 409 "glob <glob> is already protected", before the hub is called. On Parley the rule is written first among the policy's rules as `outpost-<rule id>`, with paths [glob] and require {checks: outpost-gate, outpost-review, outpost-release, fresh_checks: true, block}, and stored only once the hub accepted it: a hub that does not answer within 10 seconds answers 503 "hub <name> unreachable: <reason>", one that refuses 502 "hub answered <status>: <message>". On GitHub and plain Git the rule is Outpost's alone.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `ref` | path | string | yes | A workspace's id, else its name. |

**Body** (`application/json`, required, [ProtectRule](#protectrule)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `glob` | string | yes |  |
| `approver` | string | no |  |
| `block` | boolean | no |  |

**201**: The rule: [ProtectedPath](#protectedpath) (`application/json`).

| Status | When |
|---|---|
| 400 | `give either approver or block`, `approver must be a member`, `glob is required`, `glob <glob> is not a valid pattern` |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `workspaces:admin`) |
| 404 | `workspace not found` |
| 409 | `glob <glob> is already protected` |
| 502 | `hub answered <status>: <message>` |
| 503 | `hub <name> unreachable: <reason>` |

#### `DELETE /workspaces/{ref}/protected`

Remove the Outpost rule protecting a glob.

**Who:** Admin; PAT `workspaces:admin`.

Only a rule Outpost wrote is removed: a glob no Outpost rule of the workspace protects, a rule of the hub's own policy included, answers 404 "no Outpost rule protects <glob>" without calling the hub. On Parley the rule `outpost-<rule id>` is removed from the policy first (503 or 502 as for protecting, and nothing changes).

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `ref` | path | string | yes | A workspace's id, else its name. |
| `glob` | query | string | yes | The protected glob; empty answers 400 "glob is required". |

**204**: Removed, no body.

| Status | When |
|---|---|
| 400 | `glob is required` |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `workspaces:admin`) |
| 404 | `no Outpost rule protects <glob>`, `workspace not found` |
| 502 | `hub answered <status>: <message>` |
| 503 | `hub <name> unreachable: <reason>` |

#### `POST /workspaces/{ref}/recheck`

Run a workspace's four checks again and store its state.

**Who:** Admin; PAT `workspaces:admin`.

The checks run on the stored workspace with its credential, in order, and the policy is never adopted. A failing `reachable`, `default_branch` or `health` check sets the state red, a failing policy check on Parley held, each with the check's message "check <name> failed: <reason>" as state_reason; otherwise the state is green with an empty reason. On GitHub items_allowed, items_reason and required_checks are decided again from the branch protection, and a weak policy an Admin accepted stays accepted and keeps work items allowed; a GitHub workspace is never held. The hub's own rules the policy check read are stored. A hub that does not answer within 10 seconds answers 503 "hub <name> unreachable: <reason>", a container engine that does not answer 503 "container engine unreachable: <reason>", and the stored state is left as it was.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `ref` | path | string | yes | A workspace's id, else its name. |

**200**: The workspace with its new state: [Workspace](#workspace) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `forbidden` (not an Admin), `insufficient permissions` (a PAT without `workspaces:admin`) |
| 404 | `workspace not found` |
| 503 | `hub <name> unreachable: <reason>`, `container engine unreachable: <reason>` |

#### `GET /workspaces/{ref}/issues`

The open issues of a workspace's hub, ordered by number.

**Who:** Member; PAT `team:read`.

Every page of the hub's open issues is read and pull requests are left out; url is the issue's web page. A hub without issues (plain Git) answers 409 "capability issues unavailable: <reason>" without being called; a hub that does not answer within 10 seconds 503 "hub <name> unreachable: <reason>", one that answers an error 502 "hub answered <status>: <message>".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `ref` | path | string | yes | A workspace's id, else its name. |

**200**: The open issues (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `issues` | array of object |  |
| `issues[].number` | integer |  |
| `issues[].title` | string |  |
| `issues[].url` | string |  |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `team:read`) |
| 404 | `workspace not found` |
| 409 | `capability issues unavailable: <reason>` |
| 502 | `hub answered <status>: <message>` |
| 503 | `hub <name> unreachable: <reason>` |

### Tasks

Overview: [Tasks](#tasks).

#### `POST /tasks`

Create a task and start its session.

**Who:** Member; PAT `tasks:drive`.

The body is checked in this order, nothing stored or started before every check passed: agent ("agent must be claude-code or codex"), model ("model must be 1 to 128 characters"), prompt ("prompt must be 1 to 100000 bytes"), title ("title must be 1 to 200 characters"), workspace by id, else name (404 "workspace not found"), base_branch, the workspace's default branch when absent, asked of the hub (400 "base branch <b> not found"; 503 "hub <name> unreachable: <reason>" when the hub does not answer), then the account the session runs on, the member's own for the agent, else the team's key (409 "connect an account for <agent>"). The task takes the next number of the install and works on the branch outpost/<number>; the title defaults to the prompt's first line that is not blank, trimmed and cut to 200 characters. The task is answered starting, its session starting in the background, or queued when the tasks starting, working or idle are at the server's awake limit. The body may also carry `for`, a member's id or username: the task is then created offered to that member, who must accept it before it starts (see [Offers and spawning](#offers-and-spawning)). The OpenAPI document does not list `for`.

**Body** (`application/json`, required, [CreateTaskRequest](#createtaskrequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `workspace` | string | yes | A workspace's id, else its name. |
| `agent` | string | yes | One of `claude-code`, `codex`. |
| `model` | string | yes | 1 to 128 characters. |
| `prompt` | string | yes | 1 to 100000 bytes; the task's first message. |
| `title` | string | no | 1 to 200 characters. |
| `base_branch` | string | no | The branch the task starts from; the workspace's default branch when absent. |
| `mode` | string | no | The permission mode; auto for claude-code and full for codex when absent. Codex runs in full mode only; one of `auto`, `full`. |

**201**: The task: [Task](#task) (`application/json`).

Example:

```sh
curl -s -X POST "$OUTPOST/api/v1/tasks" \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"workspace": "app", "agent": "claude-code", "model": "sonnet", "prompt": "Make the login test deterministic"}'
```

| Status | When |
|---|---|
| 400 | `base branch <b> not found`, `agent must be claude-code or codex`, `model must be 1 to 128 characters`, `prompt must be 1 to 100000 bytes`, `title must be 1 to 200 characters`, `base_branch must be a branch name`, `for must be a member's id or username` |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `workspace not found` |
| 409 | `connect an account for <agent>` |
| 502 | The hub answered an error. |
| 503 | `hub <name> unreachable: <reason>` |

#### `GET /tasks`

The caller's own tasks, newest first.

**Who:** Member; PAT `tasks:read`.

Only the caller's own tasks, ordered by number, newest first. With `shared=true`, instead the tasks the caller has a role on but does not own, newest first, each with `role`.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `shared` | query | string | no | Only `true`. |

**200**: The caller's tasks (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `tasks` | array of [Task](#task) |  |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `tasks:read`) |

#### `GET /tasks/{n}`

A task.

**Who:** Watcher; PAT `tasks:read`.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**200**: The task: [Task](#task) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `tasks:read`) |
| 404 | `task not found` (no role on the task) |

#### `PATCH /tasks/{n}`

Set the task's idle timeout and mode, or reassign it.

**Who:** Owner (reassign: Admin); PAT `tasks:drive`.

The owner only for mode and idle_timeout_m (a watcher or driver gets 403 "only the owner can change this"); a member with no role is answered 404 "task not found", and the task's own session 403 "a session cannot change its task's settings". A personal access token needs `tasks:drive`. An idle task sleeps once its last turn ended idle_timeout_m minutes ago and no client acted on it for 15 minutes. A value other than 5, 10, 15 and 30 answers 400 "idle_timeout_m must be 5, 10, 15 or 30". A mode other than auto and full answers 400 "mode must be auto or full", and auto for a codex task 400 "auto mode needs claude-code; codex runs in full mode"; a new mode applies from the next turn. A body with `owner` (a member's id or username) is an Admin's reassign of a task whose owner left the team; it needs no role on the task, and the OpenAPI document does not list the field.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `idle_timeout_m` | integer | no | One of `5`, `10`, `15`, `30`. |
| `mode` | string | no | One of `auto`, `full`. |

**200**: The task, with its idle timeout: [Task](#task) (`application/json`).

| Status | When |
|---|---|
| 400 | `idle_timeout_m must be 5, 10, 15 or 30`, `mode must be auto or full`, `auto mode needs claude-code; codex runs in full mode`, `owner must be a member's id or username` |
| 401 | No valid credential. |
| 403 | `only the owner can change this`, `a session cannot change its task's settings`, `only an Admin can reassign`, `a session cannot do this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `the owner is still a member; offer it instead`, `task is running`, `task is archived` (not in the OpenAPI document) |

#### `GET /tasks/{n}/transcript`

A page of the task's transcript.

**Who:** Watcher; PAT `tasks:read`.

The events after the sequence number `after`, in order, at most `limit` of them; next_after is the sequence number to continue after, null when no later event exists. The transcript grows while nobody reads it.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |
| `after` | query | integer | no | The sequence number to read after; 0 by default; at least 0. |
| `limit` | query | integer | no | At most this many events, 1 to 500; 200 by default. |

**200**: The page: [TranscriptPage](#transcriptpage) (`application/json`).

A page of two events:

```json
{
  "events": [
    {"seq": 1, "at": "2026-12-22T09:00:00Z", "kind": "user", "author": "<user id>", "data": {"text": "Make the login test deterministic", "mode": "queue"}},
    {"seq": 2, "at": "2026-12-22T09:00:04Z", "kind": "agent", "author": null, "data": {"text": "Reading the test first."}}
  ],
  "next_after": null
}
```

| Status | When |
|---|---|
| 400 | The request is malformed. |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `tasks:read`) |
| 404 | `task not found` (no role on the task) |

#### `GET /tasks/{n}/diff`

Read the branch's changes.

**Who:** Watcher; PAT `tasks:read`.

Every role. The branch's changes against its merge base with the base branch (origin's, fetched first), committed and not, untracked files included, renames found. Live while the task is awake (snapshot_at null); otherwise the snapshot taken when its last session stopped (sleep, take-over, archive or a failed start), with snapshot_at, read without starting a container. A task with neither answers 409 "no diff yet".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**200**: The diff: [TaskDiff](#taskdiff) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 404 | `task not found` (no role on the task) |
| 409 | `no diff yet` |
| 403 | `not a member of the team`, `insufficient permissions` (not in the OpenAPI document) |

#### `GET /tasks/{n}/thread`

List the task's notes, comments and mentions.

**Who:** Watcher; PAT `tasks:read`.

Every role. Oldest first.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**200**: The thread (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `entries` | array of [ThreadEntry](#threadentry) |  |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 404 | `task not found` (no role on the task) |
| 403 | `not a member of the team`, `insufficient permissions` (not in the OpenAPI document) |

#### `POST /tasks/{n}/setup`

Run the repository's .agents/setup again in the task's container.

**Who:** Driver; PAT `tasks:drive`.

For a task idle or working, .agents/setup runs again in its running container, beside a turn that runs, and its outcome is appended to the transcript as a script event; an asleep task answers 409 "task is asleep; send it a message to wake it", any other state 409 "task is not idle or working".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**202**: The setup started, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only a driver can do this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `task is asleep; send it a message to wake it`, `task is not idle or working` |

#### `POST /tasks/{n}/retry`

Start a failed task's session again.

**Who:** Owner; PAT `tasks:drive`.

The failure is cleared and the task queued for the awake limit; once a place is free its session starts again on its volume, any container of the task removed first. A clone or checkout that failed is done again in a clean directory, and a Parley task fork made before is reused. An archived task answers 409 "task is archived", any other task that has not failed 409 "task is not failed".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**202**: The session is starting again, or queued, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the owner can change this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `task is archived`, `task is not failed` |

#### `POST /tasks/{n}/stop`

End the running turn.

**Who:** Driver, not a session; PAT `tasks:drive`.

The owner or a Driver; a session token gets 403 "a session cannot do this". The running turn ends as a stop Outpost expects, with the notice "stopped by <username>", and the answer comes once it has ended, within 10 s; the task is idle and its queued messages stay queued until the next message is sent. With no turn running, 409 "no turn is running".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**200**: The task, idle: [Task](#task) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `a session cannot do this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `no turn is running` |

#### `POST /tasks/{n}/archive`

Archive a task.

**Who:** Owner; PAT `tasks:drive`.

The start running for the task is cancelled, its agent stopped and its container removed; its queued messages are cancelled. The task's volume is kept until 30 days after the archive, when it is deleted and files_deleted_at set; the task and its transcript stay readable. Its place under the awake limit goes to the oldest queued task. Its scheduled check-ins are cancelled. An archived task answers 409 "task is archived".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**200**: The task, archived: [Task](#task) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the owner can change this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `task is archived` |

### Task messages, notes and comments

Overview: [Task messages, notes and comments](#task-messages-notes-and-comments).

#### `POST /tasks/{n}/messages`

Send a message to the task's agent.

**Who:** Driver; PAT `tasks:drive`.

The text is 1 to 100000 bytes (400 "text must be 1 to 100000 bytes"); the mode is queue, the default, or steer (400 "mode must be queue or steer"). An archived task answers 409 "task is archived", a failed one 409 "task failed; retry it first". To an idle task the message is delivered at once as the next turn, whatever its mode, behind any message still queued; the agent is started again, resuming its session, when it is not running. To a task queued or starting, or working with mode queue, the message is stored queued and delivered after the current turn's result, one per turn, in the order sent; its user event is appended when it is delivered. To an asleep task the message is stored queued and the task woken: it is admitted like a new start, runs .agents/resume and its services, appends the notice "woken by a message", and then takes the message as its next turn. With mode steer to a working Claude Code task its user event is appended and the message is written to the agent during the current turn; a working Codex task answers 409 "codex takes messages between turns; send it queued". A refused message is not stored.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**Body** (`application/json`, required, [SendMessageRequest](#sendmessagerequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `text` | string | yes | 1 to 100000 bytes. |
| `mode` | string | no | One of `queue`, `steer`; default `queue`. |

**201**: The message, delivered or queued: [TaskMessage](#taskmessage) (`application/json`).

Example:

```sh
curl -s -X POST "$OUTPOST/api/v1/tasks/42/messages" \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"text": "Run the tests again", "mode": "steer"}'
```

| Status | When |
|---|---|
| 400 | `text must be 1 to 100000 bytes`, `mode must be queue or steer` |
| 401 | No valid credential. |
| 403 | `only a driver can do this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `task is archived`, `task failed; retry it first`, `codex takes messages between turns; send it queued` |

#### `GET /tasks/{n}/messages`

The task's queued messages, oldest first.

**Who:** Watcher; PAT `tasks:read`.

The messages waiting for a turn, in the order they will be delivered.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**200**: The queued messages (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `messages` | array of [TaskMessage](#taskmessage) |  |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `tasks:read`) |
| 404 | `task not found` (no role on the task) |

#### `DELETE /tasks/{n}/messages/{id}`

Withdraw a queued message.

**Who:** Driver (own message), owner (any); PAT `tasks:drive`.

A driver withdraws their own message, the owner anyone's (a watcher gets 403 "only a driver can do this", a driver on another member's 403 "only the owner can change this"); a member with no role is answered 404 "task not found". A personal access token needs `tasks:drive`. The sender's queued message is withdrawn and never delivered. A delivered message answers 409 "message already delivered"; a message of another sender, one withdrawn or cancelled, or an unknown id 404 "message not found".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |
| `id` | path | string | yes | The message's id. |

**204**: The message was withdrawn, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only a driver can do this`, `only the owner can change this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task), `message not found` |
| 409 | `message already delivered` |

#### `POST /tasks/{n}/notes`

Leave a note for the task's next session.

**Who:** Driver, not a session; PAT `tasks:drive`.

The owner or a Driver; a session token gets 403 "a session cannot do this", a Watcher 403 "only a driver can do this". The note is stored pending and delivered at the start of the task's next session (a start, wake, retry, resume, or the agent's relaunch after a server restart), never during a running one: its first turn is one message by outpost, "Notes for this session; follow them:" and a line "- <username>: <text>" for each pending note, oldest first, ahead of the prompt and every queued message, split between notes into several messages, each with the header, when one would pass 100000 bytes. A note to an asleep task wakes it with the reason "a note". The notes run on the owner's account.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `text` | string | yes | 1 to 10000 characters (Unicode code points). |

**201**: The note, pending: [Note](#note) (`application/json`).

| Status | When |
|---|---|
| 400 | `note must be 1 to 10000 characters` |
| 401 | No valid credential. |
| 403 | `a session cannot do this`, `only a driver can do this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `task is archived` |

#### `POST /tasks/{n}/comments`

Comment on a line of the task's diff.

**Who:** Driver, not a session; PAT `tasks:drive`.

The owner or a Driver; a session token gets 403 "a session cannot do this", a Watcher 403 "only a driver can do this". The comment is sent at once to the agent as the message "Review comment on <path>:<line>: <text>" by its author, queued behind a running turn (an asleep task is woken with the reason "a comment"), then stored. A Driver's comment runs on the Driver's own account, else a team key; with neither it answers 409 "connect an account for <agent>" and nothing is stored.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `path` | string | yes | At least 1 character. |
| `line` | integer | yes | At least 1. |
| `text` | string | yes | 1 to 10000 characters (Unicode code points). |

**201**: The comment: [DiffComment](#diffcomment) (`application/json`).

| Status | When |
|---|---|
| 400 | `path is required`, `line must be at least 1`, `comment must be 1 to 10000 characters` |
| 401 | No valid credential. |
| 403 | `a session cannot do this`, `only a driver can do this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `task is archived`, `connect an account for <agent>` |

### Task check-ins and CI waits

Overview: [Task check-ins and CI waits](#task-check-ins-and-ci-waits).

#### `POST /tasks/{n}/checkins`

Schedule a check-in.

**Who:** Driver or the task's session; PAT `tasks:drive`.

When the check-in falls due, the message "Check-in: <note>", authored by outpost, is delivered to the task as a queued message: at once to an idle task, after the current turn to a working one, and waking an asleep one. The body is checked in this order, and nothing is stored for a refused one: exactly one of at and in_minutes (400 "give either at or in_minutes"), in_minutes at least 1 (400 "in_minutes must be at least 1"), until only with every_minutes (400 "until applies to a repeating check-in"), the note of 1 to 2000 characters (400 "note must be 1 to 2000 characters"); then the first time in the future (400 "a check-in must be in the future") and at most 7 days ahead (400 "a check-in can be at most 7 days ahead"), every_minutes at least 5 (400 "a check-in can repeat at most every 5 minutes"), until at most 7 days from now (400 "a check-in can repeat for at most 7 days") and not before the first time (400 "until must be after the first time"). A repeating check-in's until is 7 days after its creation when absent. An archived task answers 409 "task is archived". Sleeping keeps a task's check-ins; archiving cancels them.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `at` | string | no | RFC 3339 time. |
| `in_minutes` | integer | no | At least 1. |
| `every_minutes` | integer | no | At least 5. |
| `until` | string | no | RFC 3339 time. |
| `note` | string | yes | 1 to 2000 characters. |

**201**: The check-in, scheduled: [Checkin](#checkin) (`application/json`).

| Status | When |
|---|---|
| 400 | `give either at or in_minutes`, `in_minutes must be at least 1`, `until applies to a repeating check-in`, `note must be 1 to 2000 characters`, `a check-in must be in the future`, `a check-in can be at most 7 days ahead`, `a check-in can repeat at most every 5 minutes`, `a check-in can repeat for at most 7 days`, `until must be after the first time`, `at must be an RFC 3339 time`, `until must be an RFC 3339 time`, `every_minutes must be a whole number of minutes` |
| 401 | No valid credential. |
| 403 | `only a driver can do this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `task is archived` |

#### `GET /tasks/{n}/checkins`

The task's check-ins.

**Who:** Watcher; PAT `tasks:read`.

The scheduled check-ins, or with all=true every one, by next_at, then id.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |
| `all` | query | boolean | no | True lists the check-ins done and cancelled too; default `false`. |

**200**: The check-ins (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `checkins` | array of [Checkin](#checkin) |  |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `tasks:read`) |
| 404 | `task not found` (no role on the task) |

#### `DELETE /tasks/{n}/checkins/{id}`

Cancel a check-in.

**Who:** Driver; PAT `tasks:drive`.

A scheduled check-in is cancelled and never delivered. An id that names no check-in of the task answers 404 "check-in not found".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |
| `id` | path | integer | yes | The check-in's id. |

**204**: The check-in is cancelled, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only a driver can do this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task), `check-in not found` |

#### `POST /tasks/{n}/ci-waits`

Wait for the CI of a branch's head.

**Who:** Driver or the task's session; PAT `tasks:drive`.

The ref's head commit is read on the workspace's hub (on Parley in the task's fork) and Outpost asks the hub for its CI every minute; the task may sleep meanwhile. When every check of the commit completed, the wait is passed (each concluded success, neutral or skipped, and one success) or failed, and "CI for <ref> at <sha7>: passed|failed" with one line "<check>: <conclusion>" per check, by name, is delivered to the task as a message by outpost, waking it when asleep; after 60 minutes without a result, "No CI result for <ref> at <sha7> after 60 minutes". When the ref's head moves while waiting, the wait is replaced by one on the new head, whose 60 minutes start again, with a notice. In this order, nothing stored for a refused wait: no ref answers 400 "ref is required", a hub without CI 409 "capability ci unavailable: plain Git reports no CI", a hub that does not answer 503 "hub <name> unreachable: <reason>", a ref the hub does not know 400 "ref <ref> not found". An archived task answers 409 "task is archived".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `ref` | string | yes | The branch, such as outpost/<number>. |

**201**: The wait: [CIWait](#ciwait) (`application/json`).

| Status | When |
|---|---|
| 400 | `ref is required`, `ref <ref> not found` |
| 401 | No valid credential. |
| 403 | `only a driver can do this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `capability ci unavailable: plain Git reports no CI`, `task is archived` |
| 502 | The hub answered an error. |
| 503 | `hub <name> unreachable: <reason>` |

### Task services, previews and the terminal

Overview: [Task services, previews and the terminal](#task-services-previews-and-the-terminal).

#### `GET /tasks/{n}/services`

List the task's services.

**Who:** Watcher; PAT `tasks:read`.

The services `.agents/services.yaml` declared at the task's last start, in the file's order: each started after `.agents/resume` on every start and wake, in the background as uid 1000 in `/outpost/repo` with resume's environment, its output in `/outpost/home/.outpost/services/<name>.log`. `running` is true while the task is awake and the service's process lives; an asleep task lists its services not running. A file that cannot be read or breaks a rule (a name not `^[a-z0-9-]{1,32}$`, a port outside 1 to 65535, a name declared twice, no command) starts none, with a notice "services.yaml: <problem>", and lists none.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**200**: The services (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `services` | array of object |  |
| `services[].name` | string |  |
| `services[].port` | integer or null |  |
| `services[].running` | boolean |  |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `tasks:read`) |
| 404 | `task not found` (no role on the task) |

#### `POST /tasks/{n}/previews`

Open a preview of a service's port.

**Who:** Watcher, not a session; PAT `tasks:drive`.

Answers a URL `/p/<ticket>/`, valid 8 hours and bound to the caller, the task and the port, under which every request is proxied to that port in the task's container without a credential, waking the task when asleep and holding it awake while in flight; a watcher's requests neither wake nor hold it, and answer 502 "preview unreachable: task is not awake" while it sleeps or is held. The port must be one a service of the task's last start declares: else 400 "port <p> is not a service of this task". An asleep task is not woken by the call. A ticket is valid up to and including `expires_at`. A ticket that is unknown, expired, of an archived task, of a user who may no longer open the task or not a preview ticket answers 404 "preview not found" under /p/; a port that does not answer within 30 s answers 502 "preview unreachable: <reason>".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `port` | integer | yes |  |

**201**: The preview (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `url` | string | /p/<ticket>/. |
| `port` | integer |  |
| `expires_at` | string | RFC 3339 time. |

| Status | When |
|---|---|
| 400 | `port <p> is not a service of this task` |
| 401 | No valid credential. |
| 403 | `a session token cannot open previews or terminals`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `task is archived` |

#### `POST /tasks/{n}/terminal`

Open a terminal in the task's container.

**Who:** Driver, not a session; PAT `tasks:drive`.

Answers a URL `/t/<ticket>`, usable once within 5 minutes (up to and including `expires_at`), bound to the caller and the task; an asleep task is woken ("woken by the terminal") and the answer does not wait for it. A WebSocket opened on the URL waits up to 60 s for the task's container to run (else HTTP 502 "terminal unavailable: <reason>"), then runs a login shell (`sh -lc 'exec ${SHELL:-sh} -l'`) as uid 1000 in `/outpost/repo` on a terminal, with TERM=xterm-256color, HOME=/outpost/home and the session's secrets, never the agent's credential. Binary frames carry input and output; a text frame `{"resize": {"cols", "rows"}}` sets the terminal's size. The connection keeps the task awake; closing it ends the shell, and the shell's end closes it. A used, expired, unknown or non-terminal ticket, one of an archived task or of a user who may no longer open the task, answers HTTP 404 "terminal not found".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**201**: The terminal (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `url` | string | /t/<ticket>. |
| `expires_at` | string | RFC 3339 time. |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only a driver can do this`, `a session token cannot open previews or terminals`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `task is archived` |

### Task access and take-over

Overview: [Task access and take-over](#task-access-and-take-over).

#### `GET /tasks/{n}/access`

Who may watch or drive the task.

**Who:** Watcher; PAT `tasks:read`.

Every member with a role on the task. A member's role is owner for the task's owner, else the higher of their grant and the general access (`team_watch` makes every member a watcher, `team_drive` a driver), else none; with none every route of the task answers 404 "task not found". A watcher reads the task, its transcript, messages, diff, thread, services, check-ins, previews and its events; a driver also sends and withdraws their own messages, sends notes and comments, stops, opens the terminal, reruns setup, schedules check-ins and CI waits, and takes over; only the owner changes access, grants, mode and idle timeout, archives, retries, withdraws another member's message and asks requests. A watcher on a driver's route gets 403 "only a driver can do this", a watcher or driver on the owner's 403 "only the owner can change this".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**200**: The access: [TaskAccess](#taskaccess) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only a driver can do this`, `only the owner can change this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:read`) |
| 404 | `task not found` (no role on the task) |

#### `PUT /tasks/{n}/access`

Set the task's general access.

**Who:** Owner, not a session; PAT `tasks:drive`.

The owner only; a session token gets 403 "a session cannot do this". `general` is `private` (the default), `team_watch` or `team_drive`, else 400 "general must be private, team_watch or team_drive".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `general` | string | yes | One of `private`, `team_watch`, `team_drive`. |

**200**: The access: [TaskAccess](#taskaccess) (`application/json`).

| Status | When |
|---|---|
| 400 | `general must be private, team_watch or team_drive` |
| 401 | No valid credential. |
| 403 | `a session cannot do this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |

#### `PUT /tasks/{n}/grants/{user}`

Grant a member watch or drive access.

**Who:** Owner, not a session; PAT `tasks:drive`.

The owner only; a session token gets 403 "a session cannot do this". `role` is `watcher` or `driver`, else 400 "role must be watcher or driver"; a user who is not a member gets 404 "member not found".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |
| `user` | path | string | yes | The member's id or username. |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `role` | string | yes | One of `watcher`, `driver`. |

**200**: The access: [TaskAccess](#taskaccess) (`application/json`).

| Status | When |
|---|---|
| 400 | `role must be watcher or driver` |
| 401 | No valid credential. |
| 403 | `a session cannot do this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `member not found`, `task not found` (no role on the task) |

#### `DELETE /tasks/{n}/grants/{user}`

Remove a member's grant.

**Who:** Owner, not a session; PAT `tasks:drive`.

The owner only; a session token gets 403 "a session cannot do this".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |
| `user` | path | string | yes | The member's id or username. |

**204**: Removed, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `a session cannot do this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |

#### `POST /tasks/{n}/takeover`

Take the task's branch over by hand.

**Who:** Driver, not a session; PAT `tasks:drive`.

The owner or a Driver; a session token gets 403 "a session cannot do this", a Watcher 403 "only a driver can do this". With no turn running, a dirty working tree is committed off to the side as "wip: taken over by <username>" with the caller as author and committer; the head, that commit or the branch's own, is pushed to the task's remote (its fork on Parley), plain and without hooks, and the branch moves to it only once pushed. The diff's snapshot is taken, the session stops as sleep stops it (the container removed, the session's token revoked) and the task is held by the caller. An asleep or failed task is taken over through a short-lived container of its image on its volume.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**200**: Where to push (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `branch` | string |  |
| `remote` | string | The URL the branch was pushed to. |
| `head` | string | The commit the branch is at. |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `a session cannot do this`, `only a driver can do this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `a turn is running; stop it first`, `task is archived`, `task is held by <username>`, `task has no repository yet` |
| 502 | `push failed: <git's message>` |

#### `POST /tasks/{n}/resume`

Give a held task back to an agent.

**Who:** Holder, owner or driver, not a session; PAT `tasks:drive`.

The holder, the owner or a Driver; a session token gets 403 "a session cannot do this". The task is queued for its next session, whose start fetches the branch, resets the repository to its head (git reset --hard, git clean -fd), appends the notice "resumed by <username> at <sha7>", then delivers the pending notes and the queued messages.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**202**: The task, queued: [Task](#task) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `a session cannot do this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `task is not held`, `task is archived` |

### The guard

Overview: [The guard](#the-guard).

#### `POST /tasks/{n}/guard`

Ask the guard about a tool call (outpost guard).

**Who:** The task's session token.

The task's session token only: anyone else is answered 403 "only a session may ask the guard", and a session token of another task 403 "this token is limited to task <n>". The body is the agent's PreToolUse hook input, or the pre-push hook's call. The call is classified as push, network, write or none. In a turn that started in mode `full` it is allowed at once by `mode`; a call that is not risky is allowed at once by `rules`; neither is recorded. A pre-push check is allowed at once when the turn holds an allowed `git push` it has not used, which it uses. Any other risky call is held, a network call reusing the undecided action of its host. 400 "tool_name is required".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `hook_event_name` | string | no |  |
| `tool_name` | string | yes | At least 1 character. |
| `tool_input` | object | no |  |
| `cwd` | string | no |  |

**201**: The action's state: [GuardVerdict](#guardverdict) (`application/json`).

| Status | When |
|---|---|
| 400 | `tool_name is required` |
| 401 | No valid credential. |
| 403 | `only a session may ask the guard`, `this token is limited to task <n>` |

#### `GET /tasks/{n}/guard/{id}`

Wait for a held action's verdict.

**Who:** The task's session token.

The task's session token only, as for POST. Answers the action once it is allowed or refused, or after `wait` seconds of real time with its state then. 400 "wait must be 0 to 60"; 404 "guarded action not found".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |
| `id` | path | string | yes |  |
| `wait` | query | string | no | A decimal number of seconds from 0 to 60; 0 by default; matches `^[0-9]+(\.[0-9]+)?$`. |

**200**: The action's state: [GuardVerdict](#guardverdict) (`application/json`).

| Status | When |
|---|---|
| 400 | `wait must be 0 to 60` |
| 401 | No valid credential. |
| 403 | `only a session may ask the guard`, `this token is limited to task <n>` |
| 404 | `guarded action not found` |

### Work items

Overview: [Work items](#work-items).

#### `POST /items`

Create a work item.

**Who:** Member; PAT `items:write`.

A member creates an item on a workspace that allows items and has a spec root, numbered across the install, owned by the caller, in state new. The body is checked first (400 naming the field: an absent workspace answers "workspace is required"), then the workspace (404 "workspace not found"; 409 with its items_reason or "initialise spec first"); nothing is stored on a refusal. With plan true (the default) the item is planning at once and its planner waits for the loop. item.created is published to every member. A personal access token needs items:write, else 403 "this token lacks scope items:write". The item is made of exactly one source: title and text; an issue of the workspace's hub, whose title (cut to 199 characters and "…" past 200) and body become the item's, an empty body giving "Imported from issue <n>: <title>" (404 "issue <n> not found", 409 "no issues on this hub" on plain Git); or a package active on the default branch, read with speca in a probe container, which makes the item ready with that package and its title, without planning (404 "package <NN> not found on <branch>", 409 "package <NN> is <status>, not active"). issue with text answers 400 "give either text or issue"; package with another source 400 "give only one of text, issue and package". The body may also carry `for`, a member's id or username: the item is then created offered to that member, and plans, when asked, once they accept it. The OpenAPI document does not list `for`.

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `workspace` | string | yes | The workspace's id or name. |
| `kind` | string | yes | One of `feature`, `defect`, `change`. |
| `title` | string | no | 1 to 200 characters (Unicode code points). |
| `text` | string | no | 1 to 100000 characters (Unicode code points). |
| `issue` | integer | no | The number of an issue of the workspace's hub, in place of title and text; at least 1. |
| `package` | string | no | The number of a package active on the default branch, in place of title and text. |
| `plan` | boolean | no | Default `true`. |
| `plan_approval` | boolean | no | Whether the plan waits for the owner's decision; default `true`. |

**201**: The item: [Item](#item) (`application/json`).

| Status | When |
|---|---|
| 400 | `workspace is required`, `give either text or issue`, `give only one of text, issue and package`, `body must be a JSON object`, `kind must be feature, defect or change`, `title must be 1 to 200 characters`, `text must be 1 to 100000 characters`, `issue must be an issue's number`, `package must be a package's number`, `for must be a member's id or username` |
| 401 | No valid credential. |
| 403 | `this token lacks scope items:write`, `not a member of the team` |
| 404 | `workspace not found`, `issue <n> not found`, `package <NN> not found on <branch>` |
| 409 | `initialise spec first`, `no issues on this hub`, `package <NN> is <status>, not active` |

#### `GET /items`

List the work items.

**Who:** Member; PAT `items:read`.

Every member reads every item, newest first, filtered by every parameter given.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `state` | query | string | no | An item state; another answers 400 "unknown state <state>". |
| `workspace` | query | string | no | A workspace's id or name. |
| `mine` | query | boolean | no | Only the caller's items. |

**200**: The items (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `items` | array of [Item](#item) |  |

| Status | When |
|---|---|
| 400 | `unknown state <state>` |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `this token lacks scope items:read` |

#### `GET /items/{n}`

Read a work item.

**Who:** Member; PAT `items:read`.

Every member reads every item.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The item's number; at least 1. |

**200**: The item: [Item](#item) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `this token lacks scope items:read` |
| 404 | `item not found` |

#### `PATCH /items/{n}`

Reassign a work item.

**Who:** Member (owner: Admin only); PAT `items:write`.

mode accepts full alone (400 "items run in full mode"). owner, a member's id or username, is an Admin's (403 "only an Admin can reassign an item"), while no session of the item runs (409 "a session is running").

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The item's number; at least 1. |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `owner` | string | no |  |
| `mode` | string | no | Only `full`. |

**200**: The item: [Item](#item) (`application/json`).

| Status | When |
|---|---|
| 400 | `items run in full mode`, `owner must be a member` |
| 401 | No valid credential. |
| 403 | `only an Admin can reassign an item`, `not a member of the team`, `this token lacks scope items:write` |
| 404 | `item not found` |
| 409 | `a session is running` |

#### `POST /tasks/{n}/promote`

Make a work item of a task.

**Who:** Task owner; PAT `tasks:read` and `items:write`.

The task's owner only (a watcher or driver gets 403 "only the owner can change this"); a member with no role is answered 404 "task not found". A personal access token needs tasks:read and items:write. The item is the caller's, on the task's workspace (409 with its items_reason when it takes no items), records the task's number as source_task, and its text is the task's conversation: every user and agent text in order, each under "## <the sender's username>" or "## agent". An archived task is promoted as well. With plan true (the default) the item is planning at once.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `kind` | string | yes | One of `feature`, `defect`, `change`. |
| `title` | string | yes | 1 to 200 characters (Unicode code points). |
| `plan` | boolean | no | Default `true`. |
| `plan_approval` | boolean | no | Default `true`. |

**201**: The item: [Item](#item) (`application/json`).

| Status | When |
|---|---|
| 400 | `kind must be feature, defect or change`, `title must be 1 to 200 characters` |
| 401 | No valid credential. |
| 403 | `only the owner can change this`, `the admin token has no personal accounts or secrets`, `not a member of the team`, `this token lacks scope items:write`, `this token lacks scope tasks:read` |
| 404 | `task not found` (no role on the task) |
| 409 | the workspace takes no items: the message is its `items_reason` |

#### `POST /items/{n}/plan`

Start planning a work item.

**Who:** Item owner or Admin; PAT `items:write`.

The owner or an Admin starts the planning of a new item: it is planning, and its planner session waits for the item loop. The planner runs claude-code on the owner's account with the prompt /af-spec <the item's text> --unattended --number <NN> --no-activate --result <file> (and --defect for a defect), followed by the item's pending notes. A workspace whose speca cannot run item sessions answers 409 with its spec problem, an owner without a claude-code account 409 "connect an account for claude-code", and an item that is not new, or is held, 409 "item is <state or hold>".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The item's number; at least 1. |

**202**: The item: [Item](#item) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `this token lacks scope items:write` |
| 404 | `item not found` |
| 409 | `connect an account for claude-code`, `item is <state or hold>` |

#### `POST /items/{n}/implement`

Start implementing a work item.

**Who:** Item owner or Admin; PAT `items:write`.

The owner or an Admin (else 403 "only the item's owner or an Admin can do this") starts the implementer of a ready item whose package's dependencies are finished on the workspace's default branch, as speca counts them: sealed, under .specs/archive/, or with no task pending or in_progress. They are read at once, in a probe container. The item is implementing, and its implementer session follows at once: claude-code on the owner's account with the workspace's implementer model, in mode full, on the prompt /af-impl <package dir> --unattended --no-merge --result <file>, followed by the item's pending notes. An item without a branch gets item-<n> at the default branch's head (on Parley in its fork). The loop starts a ready item the same way once its dependencies are finished, and otherwise notes "waiting for package <id>" once. Refusals change nothing and come in this order: a held item 409 "item is <hold>", a paused workspace 409 "workspace <name> is paused", an implementer that runs 409 "an implementer session is already running", an item that is not ready 409 "item is <state>", and unfinished dependencies 409 "waiting for package <id>", the first in the order tasks.json lists them. A probe that cannot read the dependencies answers 502.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The item's number; at least 1. |

**202**: The item: [Item](#item) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the item's owner or an Admin can do this`, `not a member of the team`, `this token lacks scope items:write` |
| 404 | `item not found` |
| 409 | `item is <hold>`, `workspace <name> is paused`, `an implementer session is already running`, `item is <state>`, `waiting for package <id>` |
| 502 | A probe could not read the dependencies. |

#### `POST /items/{n}/pause`

Pause a work item.

**Who:** Item owner or Admin; PAT `items:write`.

The owner or an Admin (else 403 "only the item's owner or an Admin can do this") holds the item: it starts no session until resumed. An item already held answers 409 "item is <hold>", a done or abandoned one 409 "item is <state>".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The item's number; at least 1. |

**200**: The item: [Item](#item) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the item's owner or an Admin can do this`, `not a member of the team`, `this token lacks scope items:write` |
| 404 | `item not found` |
| 409 | `item is <hold>`, `item is <state>` |

#### `POST /items/{n}/resume`

Resume a paused work item.

**Who:** Item owner or Admin; PAT `items:write`.

The owner or an Admin clears the hold paused; any other answers 409 "item is <state or hold>".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The item's number; at least 1. |

**200**: The item: [Item](#item) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `this token lacks scope items:write` |
| 404 | `item not found` |
| 409 | `item is <state or hold>` |

#### `POST /items/{n}/abandon`

Abandon a work item.

**Who:** Item owner or Admin; PAT `items:write`.

The owner or an Admin ends the item: it is abandoned with no hold, its running session is stopped and its container removed, and its open requests and decisions are cancelled. Its volume is kept until 30 days after the abandon, when it is deleted. A done item answers 409 "item is done", an abandoned one 409 "item is abandoned". A verifying or publishing item answers 409 "item is <state>", and a landing item whose land call is under way 409 "item <n>'s landing is under way".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The item's number; at least 1. |

**200**: The item: [Item](#item) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `this token lacks scope items:write` |
| 404 | `item not found` |
| 409 | `item is done`, `item is abandoned`, `item is <state>`, `item <n>'s landing is under way` |

#### `POST /items/{n}/give-back`

Give a taken-over work item back to Outpost.

**Who:** Item owner or Admin; PAT `items:write`.

The owner or an Admin clears the hold taken_over; any other answers 409 "item is <state or hold>". An item given back while it plans reads its pushed head: a package of the item that validates there is reviewed, else the item plans again. A ready, implementing or reviewing item reads the head of its branch on the hub: a head past its last version (the commit its work started from before the first) with no task of its package pending or in progress is counted as its next version; the same head with every task done has its last version gated and reviewed again; anything else starts the implementer.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The item's number; at least 1. |

**200**: The item: [Item](#item) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `this token lacks scope items:write` |
| 404 | `item not found` |
| 409 | `item is <state or hold>` |

#### `POST /items/{n}/takeover`

Take a work item over.

**Who:** Item owner or Admin; PAT `items:write`.

The owner or an Admin sets the hold taken_over and stops the item's running session, which raises no decision. The answer names the item's branch and where to push it: its fork's clone URL on Parley, else the workspace's, without credentials. A done or abandoned item, or one already held, answers 409 "item is <state or hold>". A decision answered take_over does the same.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The item's number; at least 1. |

**200**: The item's branch and its remote (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `branch` | string |  |
| `remote` | string |  |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `this token lacks scope items:write` |
| 404 | `item not found` |
| 409 | `item is <state or hold>` |

#### `POST /items/{n}/notes`

Leave a note for the item's next session.

**Who:** Member, a person; PAT `items:write`.

Any member may leave a note; the note is delivered at the item's next session.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The item's number; at least 1. |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `text` | string | yes | 1 to 10000 characters (Unicode code points). |

**201**: The note, pending: [Note](#note) (`application/json`).

| Status | When |
|---|---|
| 400 | `note must be 1 to 10000 characters` |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `this token lacks scope items:write`, `the admin token has no personal accounts or secrets` |
| 404 | `item not found` |

#### `GET /items/{n}/thread`

Read the item's thread.

**Who:** Member; PAT `items:read`.

The item's notices and notes, in the order they were added.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The item's number; at least 1. |

**200**: The thread (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `entries` | array of object |  |
| `entries[].type` | string | One of `notice`, `note`. |
| `entries[].id` | string |  |
| `entries[].text` | string |  |
| `entries[].author` | [UserRef](#userref) |  |
| `entries[].state` | string | One of `pending`, `delivered`. |
| `entries[].created_at` | string | RFC 3339 time. |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `this token lacks scope items:read` |
| 404 | `item not found` |

#### `GET /items/{n}/versions`

List the item's versions.

**Who:** Member; PAT `items:read`.

The versions Outpost counted of the item's branch, the first first: a head of the branch on the hub that differs from the last version (the commit the work started from before the first), on which `speca` shows no task of the item's package pending or in progress. `hub_version` is the change's version of the head on Parley, null elsewhere and while the hub gives none. `gate` is pending, passed, failed or blocked; `review` pending, passed, failed or skipped.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The item's number; at least 1. |

**200**: The versions (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `[].version` | integer | At least 1. |
| `[].sha` | string |  |
| `[].hub_version` | integer or null |  |
| `[].gate` | string | One of `pending`, `passed`, `failed`, `blocked`. |
| `[].gate_summary` | string |  |
| `[].review` | string | One of `pending`, `passed`, `failed`, `skipped`. |
| `[].review_summary` | string |  |
| `[].created_at` | string | RFC 3339 time. |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `this token lacks scope items:read` |
| 404 | `item not found` |

#### `POST /items/{n}/land`

Land the item now.

**Who:** Item owner or Admin; PAT `items:write`.

The item's owner or an Admin. The route reads the workspace's policy and syncs its default branch, then answers 202 with the item when it may land, the loop woken to land it within a tick; otherwise 409 with the first condition it does not meet: "item is <state or hold>", "workspace <name> is paused", "workspace <name> is <state>", "policy no longer requires <check>", "item <m> is landing", "item <m> lands first", "waiting for approval by <username>", "waiting for the <kind> decision", "origin has diverged", "the sync of <branch> answered <result>" or "the health command has not passed on <sha7>". A hub that does not answer is 502.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The item's number; at least 1. |

**202**: The item, whose landing starts: [Item](#item) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `this token lacks scope items:write` |
| 404 | `item not found` |
| 409 | `item is <state or hold>`, `workspace <name> is paused`, `workspace <name> is <state>`, `policy no longer requires <check>`, `item <m> is landing`, `item <m> lands first`, `waiting for approval by <username>`, `waiting for the <kind> decision`, `origin has diverged`, `the sync of <branch> answered <result>`, `the health command has not passed on <sha7>` |
| 502 | The hub did not answer. |

#### `GET /items/{n}/lands`

List the item's land attempts.

**Who:** Member; PAT `items:read`.

Every attempt to land a version of the item, the first first: `attempt` counts the item's attempts, `result` is landed, conflict, failed or policy_blocked, and `reason` is the hub's or the merge's message ('' for a landing). An item is attempted at most once a tick; three failures in a row ask every Admin about origin, and a second conflict in a row asks the owner.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The item's number; at least 1. |

**200**: The land attempts (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `[].item_number` | integer | At least 1. |
| `[].version` | integer | At least 1. |
| `[].attempt` | integer | At least 1. |
| `[].result` | string | One of `landed`, `conflict`, `failed`, `policy_blocked`. |
| `[].reason` | string |  |
| `[].created_at` | string | RFC 3339 time. |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `this token lacks scope items:read` |
| 404 | `item not found` |

### Offers and spawning

Overview: [Offers and spawning](#offers-and-spawning).

#### `POST /tasks/{n}/offer`

Offer a task to another member.

**Who:** Task owner, not a session; PAT `tasks:drive`.

The task's owner; a personal access token needs `tasks:drive`. The member gets a confirm request "Accept task <n> '<title>' from <username>?" that only they answer. Yes makes them the owner: the previous owner keeps a driver grant, the agent restarts on the new owner's account, personal secrets and Git identity before the next turn, the task's open requests addressed to the previous owner go to the new one, and every open child of the task the previous owner holds is offered to the same member. No declines the offer. Archiving the task withdraws an open offer. Refusals: 400 "cannot offer to yourself", 400 "member not found", 403 "only the owner can change this", 403 "a session cannot do this", 409 "an offer is already open", 409 "task is archived".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes |  |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `to` | string | yes | The member's id or username. |

**201**: The open offer: [Offer](#offer) (`application/json`).

| Status | When |
|---|---|
| 400 | `cannot offer to yourself`, `member not found`, `to must be a member's id or username` |
| 401 | No valid credential. |
| 403 | `only the owner can change this`, `a session cannot do this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `an offer is already open`, `task is archived` |

#### `POST /items/{n}/offer`

Offer an item to another member.

**Who:** Item owner; PAT `items:write`.

The item's owner; a personal access token needs `items:write`. As for a task, without the driver grant: the item's next session runs on the new owner's account and secrets, and its open split children are offered too. Abandoning the item withdraws an open offer. A done or abandoned item answers 409 "item is <state>".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes |  |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `to` | string | yes | The member's id or username. |

**201**: The open offer: [Offer](#offer) (`application/json`).

| Status | When |
|---|---|
| 400 | `cannot offer to yourself`, `member not found`, `to must be a member's id or username` |
| 401 | No valid credential. |
| 403 | `only the owner can change this`, `not a member of the team`, `insufficient permissions` (a PAT without `items:write`) |
| 404 | `item not found` |
| 409 | `item is <state>`, `an offer is already open` |

#### `POST /offers/{id}/withdraw`

Withdraw an open offer.

**Who:** The offer's maker; PAT `tasks:drive` or `items:write`.

The owner who made the offer; a personal access token needs `tasks:drive` for a task's offer, `items:write` for an item's. The offer's request is cancelled. Anyone else answers 403 "only the owner can change this"; an offer no longer open answers 409 "offer is <state>".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**200**: The withdrawn offer: [Offer](#offer) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the owner can change this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive` or `items:write`) |
| 404 | `offer not found` |
| 409 | `offer is <state>` |

#### `POST /tasks/{n}/spawn`

Spawn a child of a task from its pushed head.

**Who:** The task's session token.

Only task n's own session token (MCP spawn_task); a person's credential answers 403 "only a session may spawn", a spawned task 403 "a spawned task cannot spawn". The child starts at the head task n's branch pushed, which must be a commit of its own: 409 "push a starting commit first" when nothing was pushed or origin's base branch already holds it. On a workspace with a spec root (task n's, or another of the same repository) the child is an item planning the brief, titled with its first non-blank line; else a task on a new branch at that commit, with task n's base branch, agent and model unless given. The child is owned by task n's owner. Under an auto parent a child task runs auto, and a codex task or any item is refused with 409. The child's first result comes to task n as a message "Result of <task|item> <m>: <text>". The team may spawn `--spawns-per-day` children a UTC day (default 50): past it, 429 "spawn limit reached; resets at <time>".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes |  |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `brief` | string | yes | 1 to 100000 bytes. |
| `workspace` | string | no | A workspace of the same repository, by id or name. |
| `agent` | string | no | One of `claude-code`, `codex`. |
| `model` | string | no |  |
| `mode` | string | no | One of `auto`, `full`. |

**201**: The child (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `kind` | string | One of `task`, `item`. |
| `number` | integer |  |
| `parent` | object |  |
| `parent.kind` | string | Only `task`. |
| `parent.number` | integer |  |
| `owner` | [Person](#person) |  |
| `base_sha` | string |  |

| Status | When |
|---|---|
| 400 | `brief must be 1 to 100000 bytes` |
| 401 | No valid credential. |
| 403 | `only a session may spawn`, `a spawned task cannot spawn`, `not a member of the team` |
| 404 | `task not found` (no role on the task) |
| 409 | `push a starting commit first`, `a work item runs in full mode; the parent is auto`, `codex runs only in full; the parent is auto` |
| 429 | `spawn limit reached; resets at <time>` |

### Requests, decisions and rules

Overview: [Requests, decisions and rules](#requests-decisions-and-rules).

#### `POST /tasks/{n}/requests`

Ask a person (request_human).

**Who:** Owner or the task's session; PAT `tasks:drive`.

The request is stored open and answered at once; the agent's turn goes on. `kind` is `question` (a free answer), `choice` (one of `options`, 2 to 10, distinct) or `confirm` (yes or no). `to` is a member's id or username, by default the task's owner; anyone who may not answer for the task (here anyone but its owner) is replaced by the owner, with the notice "request addressed to <owner>: <to> cannot answer for this task". The notice "asked <username>: <question>" is appended. In this order, nothing stored for a refused request: 400 "kind must be question, choice or confirm", "question must be 1 to 2000 characters", "choice needs 2 to 10 options", "options must be distinct", "options apply to choice"; 409 "task is archived".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `n` | path | integer | yes | The task's number; at least 1. |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `kind` | string | yes | One of `question`, `choice`, `confirm`. |
| `question` | string | yes | 1 to 2000 characters. |
| `options` | array of string | no |  |
| `to` | string | no | A member's id or username. |

**201**: The request: [Request](#request) (`application/json`).

| Status | When |
|---|---|
| 400 | `kind must be question, choice or confirm`, `question must be 1 to 2000 characters`, `choice needs 2 to 10 options`, `options must be distinct`, `options apply to choice` |
| 401 | No valid credential. |
| 403 | `only the owner can change this`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `task not found` (no role on the task) |
| 409 | `task is archived` |

#### `POST /requests/{id}/answer`

Answer a request.

**Who:** Addressee, a person; PAT `tasks:drive`.

The request's addressee, or a driver of its task when it is addressed to the task's owner, with a person's credential (a personal access token needs `tasks:drive`). The request is marked answered, recorded as `request.answer` in the audit log, and "Answer to \"<question>\": <answer>" is sent to the task as a queued message by the answerer, waking it when asleep. Refusals change nothing: 403 "only a person can answer" (the admin token), "this token is limited to task <n>" (a session token), "this request is addressed to <username>"; 404 "request not found"; 409 "request already answered", "request cancelled"; 400 "answer must be one of: <options>", "answer must be yes or no", "answer must be 1 to 10000 characters". With `record` {form} the answer is written down as a rule after it took effect (see `GET /rules/{id}`), and the view carries it as `rule`, null when it could not be written (the task's transcript, or the item's notices for an item's request, then holds "rule not written: <step> failed: <reason>"); 400 "record form must be adr, steering or decision" refuses a record without one of those forms, before anything is stored.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `answer` | string | yes | For `choice` one of the options, for `confirm` yes or no, else 1 to 10000 characters. |
| `record` | [Record](#record) | no |  |

**200**: The answered request, with rule when record was given: [Request](#request) with one more field (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `rule` | [Rule](#rule) or null |  |

| Status | When |
|---|---|
| 400 | `answer must be one of: <options>`, `answer must be yes or no`, `answer must be 1 to 10000 characters`, `record form must be adr, steering or decision` |
| 401 | No valid credential. |
| 403 | `only a person can answer`, `this token is limited to task <n>`, `this request is addressed to <username>`, `not a member of the team`, `insufficient permissions` (a PAT without `tasks:drive`) |
| 404 | `request not found` |
| 409 | `request already answered`, `request cancelled` |

#### `GET /decisions/{id}`

Show a decision.

**Who:** Addressee or task owner; PAT `tasks:read`.

The decision's addressee, its task's owner, and a driver of the task when the decision is addressed to the owner; anyone else is answered 404 "decision not found". A personal access token needs `tasks:read`.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**200**: The decision: [Decision](#decision) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `tasks:read`) |
| 404 | `decision not found` |

#### `POST /decisions/{id}/answer`

Answer a decision.

**Who:** Addressee, a person; PAT `decisions:answer`.

The decision's addressee, or a driver of its task when it is addressed to the task's owner (an approval only by its addressee: 403 "only the addressee can answer an approval"), with a person's credential. The decision is marked answered once, with `decision.answer` in the audit log, and then the option takes effect; if that fails, the failure is logged and the answer stands. No timer ever answers a decision. Refusals change nothing: 403 "only a person can answer" (the admin token), "this token is limited to task <n>" (a session token), "insufficient permissions", "this decision is addressed to <username>"; 404 "decision not found"; 400 "option must be one of: <options>", "comment must be at most 2000 characters"; 409 "decision already answered: <option> by <username>", "decision cancelled" (its task was archived). With `record` {form} the answer is written down as a rule once the option took effect (see `GET /rules/{id}`), and the view carries it as `rule`, null when it could not be written (the task's transcript or the item's notices then hold "rule not written: <step> failed: <reason>"). Refused before anything is stored: 400 "record form must be adr, steering or decision", "record does not apply to a rule decision". A rule decision is answered by the rule's author only (403 "only <username> can answer this rule decision"), and its option revise needs the new text as the comment (400 "revise needs the new text as its comment"); see `GET /rules/{id}`.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `option` | string | yes | One of the decision's `options`. |
| `comment` | string | no | At most 2000 characters. |
| `record` | [Record](#record) | no |  |

**200**: The answered decision, with rule when record was given: [Decision](#decision) with one more field (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `rule` | [Rule](#rule) or null |  |

| Status | When |
|---|---|
| 400 | `option must be one of: <options>`, `comment must be at most 2000 characters`, `record form must be adr, steering or decision`, `record does not apply to a rule decision`, `revise needs the new text as its comment` |
| 401 | No valid credential. |
| 403 | `only the addressee can answer an approval`, `only a person can answer`, `this token is limited to task <n>`, `insufficient permissions` (a PAT without `decisions:answer`), `this decision is addressed to <username>`, `only <username> can answer this rule decision`, `not a member of the team` |
| 404 | `decision not found` |
| 409 | `decision already answered: <option> by <username>`, `decision cancelled` |

#### `GET /rules/{id}`

Read a rule.

**Who:** Member.

A member reads a rule an answer was recorded as: its form, the file it writes, the branch rule-<id> and the change opened from it (null where the hub has none), its text, and its state: proposed while its author decides, approved, landed or discarded, with the reason it did not land. 404 "rule not found". Only the rule's author answers its rule decision (403 "only <username> can answer this rule decision"): approve reports outpost-gate, outpost-review and outpost-release passed with the summary "rule approved by <username>" and lands the change through the hub (on Parley then pushing the default branch to origin), or on plain Git merges rule-<id> into the default branch with a merge commit and pushes it; it is not landed when an item of the workspace is landing as the landing starts. revise (400 "revise needs the new text as its comment" without one) commits the comment as the new text and asks again; a revise that fails leaves "rule <id> not revised: <reason>" and asks again with the text as it was. discard abandons the change and marks the rule discarded; a change the hub keeps open leaves "rule <id> discarded; change <n> not closed: <reason>". A landing that fails keeps the rule approved with its reason ("land failed: <error>", "push failed: <git's message>", "item <m> is landing", "change <n> has no version for <sha7>"), or landed with "landed; push to origin failed: <error>", and notifies the author with rule_failed.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | integer | yes |  |

**200**: The rule: [Rule](#rule) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team` |
| 404 | `rule not found` |

#### `POST /rules/{id}/land`

Land an approved rule again.

**Who:** The rule's author.

The rule's author retries a landing that failed: an approved rule is landed again; a landed rule whose push to origin failed is pushed again, and nothing else. 403 "only <username> can land this rule"; 404 "rule not found"; 409 "rule is landed" (nothing left to do), "rule is not approved".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | integer | yes |  |

**200**: The rule after the attempt: [Rule](#rule) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only <username> can land this rule`, `not a member of the team` |
| 404 | `rule not found` |
| 409 | `rule is landed`, `rule is not approved` |

### Inbox, notifications, brief and stats

Overview: [Inbox, notifications, brief and stats](#inbox-notifications-brief-and-stats).

#### `GET /me/inbox`

What waits for the caller, and what the caller waits for.

**Who:** Member, a person; PAT `tasks:read`.

`needs_you` is the open requests and decisions addressed to the caller and `waiting_on` the open ones of the caller's tasks addressed to others, both oldest first (then by id). `mentions` is the caller's mentions, oldest first: a message, note or comment of a task that named @<username> of the caller while the caller had a role on it, or after its owner granted the caller watch access. `done` is the caller's finished items, oldest first: an entry is added when an item of theirs is published, and stays until they remove it. The answer may hold further sections, each under its own name; a section that fails answers 500.

**200**: The inbox (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `needs_you` | array of [InboxAsk](#inboxask) |  |
| `waiting_on` | array of [InboxAsk](#inboxask) |  |
| `mentions` | array of [Mention](#mention) |  |
| `done` | array of [DoneEntry](#doneentry) |  |

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `tasks:read`), `the admin token has no personal accounts or secrets` |
| 500 | A section of the answer failed. |

#### `DELETE /me/mentions/{id}`

Remove a mention from the caller's inbox.

**Who:** Member, a person; PAT `tasks:read`.

Only the inbox entry goes: the task's thread keeps the mention. Another member's entry answers 404 "mention not found".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**204**: Removed, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `tasks:read`), `the admin token has no personal accounts or secrets` |
| 404 | `mention not found` |

#### `DELETE /me/done/{id}`

Remove a finished item from the caller's inbox.

**Who:** Member, a person; PAT `items:read`.

Only the inbox entry goes: the item keeps its thread. Another member's entry answers 404 "entry not found".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**204**: Removed, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `this token lacks scope items:read`, `the admin token has no personal accounts or secrets` |
| 404 | `entry not found` |

#### `GET /me/notifications`

The caller's notification settings.

**Who:** Member, a person; PAT `me:manage`.

Every type is shown in the browser unless turned off; no webhook is set at first. The webhook's secret is never shown again after the PATCH that set its url.

**200**: The settings: [NotificationSettings](#notificationsettings) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `me:manage`), `the admin token has no personal accounts or secrets` |

#### `PATCH /me/notifications`

Change the caller's notification settings.

**Who:** Member, a person; PAT `me:manage`.

`browser` sets whether each type is shown in the browser (the `browser` field of its notification event). `webhook` sets the webhook, or removes it with null. Checked in this order: 400 "unknown notification type <type>" for a browser type, then for a webhook type; then the url, 400 "webhook url is required" when none is given or stored and "webhook url must be http or https". A webhook set without types takes every type; a stored one keeps its types. A new url gets a new signing secret, 64 hex characters, answered in this response only: each delivery is POSTed as JSON {id, type, title, body, link, created_at} with the header `X-Outpost-Signature: sha256=<hex HMAC-SHA256 of the body keyed with the secret string>`, a 2xx within 10 s counting as delivered, else retried 1, 3 and 6 minutes after the attempt before, then failed.

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `browser` | object | no | For each notification type, whether the browser shows it. |
| `webhook` | null or object | no | The webhook; null removes it. |
| `webhook.url` | string | no | A URL. |
| `webhook.types` | array of [NotificationType](#notificationtype) | no |  |

**200**: The settings, with webhook.secret when the url is new: [NotificationSettings](#notificationsettings) (`application/json`).

| Status | When |
|---|---|
| 400 | `unknown notification type <type>`, `webhook url is required`, `webhook url must be http or https` |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `me:manage`), `the admin token has no personal accounts or secrets` |

#### `GET /me/brief/settings`

The caller's daily brief settings.

**Who:** Member, a person; PAT `me:manage`.

`time` is the local HH:MM the brief is sent at, null while it is off (the default); `tz` the time zone, UTC until set.

**200**: The settings: [BriefSettings](#briefsettings) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `me:manage`), `the admin token has no personal accounts or secrets` |

#### `PATCH /me/brief`

Set the caller's daily brief.

**Who:** Member, a person; PAT `me:manage`.

`time` HH:MM, 00:00 to 23:59, or null to turn the brief off; `tz` an IANA time zone. Checked in this order: 400 "time must be HH:MM", then 400 "unknown time zone <tz>". A field left out keeps its stored value. The brief is sent once per local day, at the first tick (every minute) at or after the time: a time a daylight-saving change skips is sent the gap later, a time it repeats at its first occurrence. It is a notification of type brief, titled "Your brief for <local date>", linking /me/brief, whose body is the brief's text.

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `time` | string or null | no | Matches `^([01][0-9]\|2[0-3]):[0-5][0-9]$`. |
| `tz` | string | no |  |

**200**: The settings: [BriefSettings](#briefsettings) (`application/json`).

| Status | When |
|---|---|
| 400 | `time must be HH:MM`, `unknown time zone <tz>` |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `me:manage`), `the admin token has no personal accounts or secrets` |

#### `GET /me/brief`

The caller's brief now, over the 24 hours before.

**Who:** Member, a person; PAT `me:manage`.

`finished`: the caller's tasks that finished turns ("3 turns finished"), and items moved to done, landed (verifying), reverted (planning by a revert) or abandoned. `waiting`: the open asks addressed to the caller, not of an archived task. `spent`: the tokens of the turns run on the caller's accounts and of the sessions of the caller's items. `text` is the notification's body: "Finished:", a line per entry or "nothing", "Needs you: <n>", "Spent: <n> tokens".

**200**: The brief: [Brief](#brief) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `me:manage`), `the admin token has no personal accounts or secrets` |

#### `GET /stats`

The team's numbers over the last days.

**Who:** Member.

The window is [now - days x 24 h, now]. tasks.created and items.created count rows created in it; tasks.finished counts tasks archived in it; items done, abandoned and reverted count moves into done, abandoned, and planning by a revert; landings counts land attempts whose result is landed. tokens sums the turns' usage and the item sessions'; by_member lists the members with tokens above 0 (turns run on their accounts, sessions of their items), most first, then by username. Turns on a team key count in tokens only. Checked in this order: 400 "days must be 1 to 90", then 404 "workspace not found".

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `workspace` | query | string | no | A workspace's name. |
| `days` | query | integer | no | 1 to 90; default `7`. |

**200**: The numbers: [Stats](#stats) (`application/json`).

| Status | When |
|---|---|
| 400 | `days must be 1 to 90` |
| 401 | No valid credential. |
| 403 | `not a member of the team` |
| 404 | `workspace not found` |

### Events and MCP

Overview: [Events and MCP](#events-and-mcp).

#### `GET /events`

The stream of the changes the caller may see.

**Who:** Member; PAT `team:read` (`tasks:read` for task events).

A member's credential; a personal access token needs `team:read`, and without `tasks:read` no task event is sent. Server-sent events: every event the caller may see after the id given by the Last-Event-ID header, else by `after`, else the newest id issued, in order, then each new one as it is committed. Each event is `id: <id>`, `event: <type>` and `data: <one-line JSON>` lines and a blank line, the data an Event. A task's events go to every member with a role on the task, a workspace's to every member. An idle stream sends the comment line `: keepalive` every 15 s; a stream more than 1000 events behind is closed, and the client reconnects with its last id. An id below the highest pruned (events are kept 7 days) answers 410 "event <id> is older than 7 days; reload", one above the newest id issued 400 "unknown event id <id>", one that is not a whole number 400 "after must be an event id". See [The event stream](#the-event-stream) for the wire format and a client example.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `Last-Event-ID` | header | string | no | The id of the last event received; wins over after. |
| `after` | query | string | no | The event id to stream after. |
| `task` | query | integer | no | Only this task's events. Needs `tasks:read`; a task that is not the caller's answers 404 "task not found"; at least 1. |

**200**: The stream (`text/event-stream`).

| Status | When |
|---|---|
| 400 | `unknown event id <id>`, `after must be an event id` |
| 401 | No valid credential. |
| 403 | `not a member of the team`, `insufficient permissions` (a PAT without `team:read`) |
| 404 | `task not found` |
| 410 | `event <id> is older than 7 days; reload` |

#### `POST /mcp`

The MCP server: one JSON-RPC 2.0 request per POST.

**Who:** Any valid credential.

Any credential apikit accepts; the REST request a tool runs applies every other check. One JSON-RPC 2.0 request per POST, answered 200 application/json with its id: initialize (protocolVersion "2025-06-18", capabilities {tools: {listChanged: false}}, serverInfo {name: "outpost", version}), ping, tools/list (every tool with its name, description and inputSchema, ordered by name) and tools/call. A tool call runs one REST request on the server with the caller's Authorization header and answers {content: [{type: text, text}], structuredContent, isError: false} with the REST body, an empty body as {}, or {content: [{type: text, text: <the API's message>}], isError: true}. No tool answers a request or a decision. A notification (no id) answers 202 with no body. Errors are JSON-RPC errors: -32700 "parse error", -32600 "invalid request", -32601 "method not found", -32602 "unknown tool <name>", "missing argument <name>" or "argument <name> must be <type>". The OpenAPI document names nine tools; the server registers eighteen, listed with their routes under [MCP](#mcp).

**Body** (`application/json`, required):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `jsonrpc` | string | yes | Only `2.0`. |
| `id` | string or integer | no |  |
| `method` | string | yes |  |
| `params` | object | no |  |

**200**: The JSON-RPC answer (`application/json`):

| Field | Type | Meaning |
|---|---|---|
| `jsonrpc` | string |  |
| `id` | any |  |
| `result` | object |  |
| `error` | object |  |
| `error.code` | integer |  |
| `error.message` | string |  |

**202**: A notification, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |

#### `GET /mcp`

Not served; MCP is POST only.

**Who:** Not served.

| Status | When |
|---|---|
| 405 | `method not allowed` |

#### `DELETE /mcp`

Not served; MCP is POST only.

**Who:** Not served.

| Status | When |
|---|---|
| 405 | `method not allowed` |

### Users (admin token)

Overview: [Users (admin token)](#users-admin-token).

#### `POST /users`

Create a user.

**Who:** Admin token.

Only the bootstrap admin token; any other credential answers 403 "only the admin token may call this endpoint".

**Body** (`application/json`, required, [CreateUserRequest](#createuserrequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `username` | string | yes |  |
| `email` | string | yes |  |
| `provider` | string | yes |  |
| `provider_id` | string | yes |  |

**201**: A user: [User](#user) (`application/json`).

| Status | When |
|---|---|
| 400 | The request is malformed. |
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 409 | `username already exists`, `email already exists`, `provider identity already exists` |

#### `GET /users`

Every user.

**Who:** Admin token.

**200**: The users: an array of [User](#user) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |

#### `GET /users/{id}`

One user.

**Who:** Admin token.

Sends an `ETag`; a matching `If-None-Match` answers 304 with no body.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**200**: A user: [User](#user) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `user not found` |

#### `PATCH /users/{id}`

Update a user's profile.

**Who:** Admin token.

The OpenAPI document lists a 304 here; the server answers 304 only to a conditional read (see [Conflicts, repeats and caching](#conflicts-repeats-and-caching)).

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**Body** (`application/json`, required, [UpdateUserRequest](#updateuserrequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `full_name` | string or null | no |  |

**200**: A user: [User](#user) (`application/json`).

**304**: Nothing changed, no body.

| Status | When |
|---|---|
| 400 | The request is malformed. |
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `user not found` |

#### `DELETE /users/{id}`

Delete a user.

**Who:** Admin token.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**204**: Deleted, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `user not found` |
| 409 | `cannot delete the last admin` |

#### `POST /users/{id}/promote`

Give a user apikit's admin role.

**Who:** Admin token.

A user created with `POST /users` cannot be promoted.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**200**: A user: [User](#user) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `user not found` |
| 409 | `local users cannot be admins` (not in the OpenAPI document) |

#### `POST /users/{id}/demote`

Give a user apikit's user role.

**Who:** Admin token.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**200**: A user: [User](#user) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `user not found` |
| 409 | `cannot demote the last admin` |

#### `POST /users/{id}/block`

Block a user.

**Who:** Admin token.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**200**: A user: [User](#user) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `user not found` |

#### `POST /users/{id}/unblock`

Unblock a user.

**Who:** Admin token.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**200**: A user: [User](#user) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `user not found` |

#### `GET /users/{id}/keys`

A user's API keys.

**Who:** Admin token.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**200**: The keys, without their secrets: an array of [KeyMeta](#keymeta) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `user not found` |

#### `DELETE /users/{id}/keys/{key_id}`

Revoke a user's API key.

**Who:** Admin token.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |
| `key_id` | path | string | yes |  |

**204**: Revoked, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `user not found`, `api key not found` |

#### `GET /users/{id}/tokens`

A user's personal access tokens.

**Who:** Admin token.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**200**: Personal access tokens, without their secrets: an array of [Token](#token) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `user not found` |

#### `POST /users/{id}/tokens`

Create a personal access token for a user.

**Who:** Admin token.

Only a user created with `POST /users` (a local user) gets a token this way.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**Body** (`application/json`, required, [CreateTokenRequest](#createtokenrequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `name` | string | yes | The token's name. |
| `permissions` | array of string | yes | Scope names, from the list under [Authentication](#authentication). |
| `expires` | integer | no | Days until the token expires. One of `0`, `30`, `60`, `90`. |

**201**: The token, shown once: [CreatedToken](#createdtoken) (`application/json`).

| Status | When |
|---|---|
| 400 | The request is malformed. |
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `user not found` |
| 409 | `tokens can be created only for local users`, `user is blocked` (not in the OpenAPI document) |

#### `DELETE /users/{id}/tokens/{token_id}`

Revoke a user's personal access token.

**Who:** Admin token.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |
| `token_id` | path | string | yes |  |

**204**: Revoked, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `user not found`, `token not found` |

### Organizations

Overview: [Organizations](#organizations).

#### `POST /orgs`

Create an organization.

**Who:** Admin token.

**Body** (`application/json`, required, [CreateOrgRequest](#createorgrequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `name` | string | yes |  |
| `slug` | string | no |  |
| `url` | string | no |  |
| `owner_id` | string or null | no |  |

**201**: An organization: [Org](#org) (`application/json`).

| Status | When |
|---|---|
| 400 | The request is malformed. |
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 409 | `organization name already exists`, `organization slug already exists` |

#### `GET /orgs`

Every organization.

**Who:** Admin token.

**200**: Organizations: an array of [Org](#org) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |

#### `GET /orgs/{id}`

One organization, to its members.

**Who:** Organization member; PAT `orgs:read`.

Sends an `ETag`; a matching `If-None-Match` answers 304 with no body.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**200**: An organization: [Org](#org) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `insufficient permissions` (a PAT without `orgs:read`) |
| 404 | `organization not found` |

#### `PATCH /orgs/{id}`

Update an organization.

**Who:** Admin token.

The OpenAPI document lists a 304 here; the server answers 304 only to a conditional read (see [Conflicts, repeats and caching](#conflicts-repeats-and-caching)).

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**Body** (`application/json`, required, [UpdateOrgRequest](#updateorgrequest)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| `name` | string or null | no |  |
| `url` | string or null | no |  |

**200**: An organization: [Org](#org) (`application/json`).

**304**: Nothing changed, no body.

| Status | When |
|---|---|
| 400 | The request is malformed. |
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `organization not found` |
| 409 | `organization name already exists` |

#### `DELETE /orgs/{id}`

Delete an organization.

**Who:** Admin token.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**204**: Deleted, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `organization not found` |

#### `POST /orgs/{id}/block`

Block an organization.

**Who:** Admin token.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**200**: An organization: [Org](#org) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `organization not found` |

#### `POST /orgs/{id}/unblock`

Unblock an organization.

**Who:** Admin token.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**200**: An organization: [Org](#org) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `organization not found` |

#### `GET /orgs/{id}/members`

An organization's members, to its members.

**Who:** Organization member; PAT `orgs:read`.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |

**200**: The members: an array of [OrgMember](#orgmember) (`application/json`).

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `insufficient permissions` (a PAT without `orgs:read`) |
| 404 | `organization not found` |

#### `PUT /orgs/{id}/members/{user_id}`

Add a user to an organization.

**Who:** Admin token.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |
| `user_id` | path | string | yes |  |

**204**: Added, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `organization not found`, `user not found` |

#### `DELETE /orgs/{id}/members/{user_id}`

Remove a user from an organization.

**Who:** Admin token.

| Parameter | In | Type | Required | Meaning |
|---|---|---|---|---|
| `id` | path | string | yes |  |
| `user_id` | path | string | yes |  |

**204**: Removed, no body.

| Status | When |
|---|---|
| 401 | No valid credential. |
| 403 | `only the admin token may call this endpoint` |
| 404 | `organization not found`, `user not found`, `membership not found` |

### Objects

The objects the routes take and answer, sorted by name. A field marked "no" under Required may be absent.

#### APIKey

| Field | Type | Required | Meaning |
|---|---|---|---|
| `key` | string | no | The API key itself, shown only in this answer. |
| `key_id` | string | no |  |
| `expires_at` | string or null | no |  |

#### AcceptedInvite

| Field | Type | Required | Meaning |
|---|---|---|---|
| `team` | object | yes |  |
| `team.id` | string | yes |  |
| `team.name` | string | yes |  |
| `role` | string | yes | One of `member`, `admin`. |

#### Account

An agent account or a team key; never its credential.

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes |  |
| `agent` | string | yes | One of `claude-code`, `codex`. |
| `kind` | string | yes | One of `subscription`, `api_key`. |
| `name` | string | yes |  |
| `created_at` | string | yes | RFC 3339 UTC with milliseconds. |

#### AddTeamKeyRequest

| Field | Type | Required | Meaning |
|---|---|---|---|
| `agent` | string | yes | One of `claude-code`, `codex`. |
| `kind` | string | no | Only `api_key`. |
| `name` | string | yes | 1 to 64 characters (Unicode code points). |
| `credential` | string | yes | 1 to 16384 bytes. |

#### AuditEntry

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | integer | yes |  |
| `at` | string | yes | RFC 3339 UTC with milliseconds. |
| `actor` | object | yes |  |
| `actor.kind` | string | yes | One of `member`, `admin_token`. |
| `actor.id` | string | yes | The member's user id; empty for the admin token. |
| `action` | string | yes | One of `invite.create`, `invite.revoke`, `invite.accept`, `member.role`, `member.remove`, `team_key.add`, `team_key.remove`, `secret.set`, `secret.delete`, `workspace.accept_weak_policy`. |
| `subject` | object | yes | An invite by its id, a member by their user id, a team key by its id, a member's secret as "<owner id>:<name>", a team secret by its name, a workspace by its id. |
| `subject.kind` | string | yes | One of `invite`, `member`, `team_key`, `member_secret`, `team_secret`, `workspace`. |
| `subject.id` | string | yes |  |
| `details` | object | yes | What else the change says, never a secret or credential value: {from, to} in team roles for member.role, {role, expires_at} for invite.create, {role} for invite.revoke and invite.accept, {agent, name} for team_key.add, {name} for workspace.accept_weak_policy, else empty. |

The server records more actions than the list above: `secret.use` and `team_account.use` (a session receiving a team secret or running on a team key), `task.access`, `task.grant`, `task.ungrant`, `task.takeover`, `task.resume`, `task.reassign`, `task.spawn`, `offer.create`, `offer.accept`, `offer.decline`, `offer.withdraw`, `item.reassign`, `item.takeover`, `item.give_back`, `request.answer` and `decision.answer`, with the subject kinds `task`, `item`, `offer`, `request` and `decision` besides those listed. The `action` filter of `GET /team/audit` takes any action name.

#### AuditPage

| Field | Type | Required | Meaning |
|---|---|---|---|
| `entries` | array of [AuditEntry](#auditentry) | yes | Newest first. |
| `next_before` | integer or null | yes | The last entry's id when more entries remain, else null. |

#### Brief

| Field | Type | Required | Meaning |
|---|---|---|---|
| `from` | string | yes | RFC 3339 time. |
| `to` | string | yes | RFC 3339 time. |
| `text` | string | yes |  |
| `finished` | array of object | yes |  |
| `finished[].kind` | string | no | One of `task`, `item`. |
| `finished[].number` | integer | no |  |
| `finished[].what` | string | no |  |
| `waiting` | array of object | yes |  |
| `waiting[].type` | string | no | One of `request`, `decision`. |
| `waiting[].id` | string | no |  |
| `waiting[].title` | string | no |  |
| `spent` | object | yes |  |
| `spent.input_tokens` | integer | no |  |
| `spent.output_tokens` | integer | no |  |
| `spent.by` | array of object | no |  |
| `spent.by[].kind` | string | no | One of `task`, `item`. |
| `spent.by[].ref` | integer | no |  |
| `spent.by[].tokens` | integer | no |  |

#### BriefSettings

| Field | Type | Required | Meaning |
|---|---|---|---|
| `time` | string or null | yes | The local HH:MM the brief is sent at; null while it is off. |
| `tz` | string | yes | The IANA time zone; UTC until set. |

#### CIWait

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | integer | yes |  |
| `ref` | string | yes |  |
| `sha` | string | yes | The commit whose CI is waited for. |
| `state` | string | yes | One of `waiting`, `passed`, `failed`, `timed_out`, `replaced`. |
| `started_at` | string | yes | RFC 3339 time. |

#### Capability

| Field | Type | Required | Meaning |
|---|---|---|---|
| `available` | boolean | yes |  |
| `reason` | string | yes | Why it is unavailable; empty when available. |

#### ChangeWorkspaceRequest

The fields to change; a field left out or null is kept.

| Field | Type | Required | Meaning |
|---|---|---|---|
| `models` | object | no | Merged role by role; a role set to null is removed. |
| `models.planner` | [Model](#model) or null | no |  |
| `models.implementer` | [Model](#model) or null | no |  |
| `models.reviewer` | [Model](#model) or null | no |  |
| `health_command` | string | no | At least 1 character. |
| `health_timeout_s` | integer | no | 1 to 3600. |
| `image` | string | no | At least 1 character. |
| `paused` | boolean | no |  |
| `allowed_hosts` | array of string | no | Hosts the workspace's tasks may reach beyond the defaults: host names, or *.domain for every host under domain; at most 100 entries. |

#### Checkin

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | integer | yes |  |
| `next_at` | string | yes | When it falls due next; RFC 3339 time. |
| `every_minutes` | integer or null | yes | The repeat; null for a single check-in. |
| `until` | string or null | yes | The last time a repeating check-in may fall due; null for a single one; RFC 3339 time. |
| `note` | string | yes |  |
| `state` | string | yes | One of `scheduled`, `done`, `cancelled`. |
| `created_at` | string | yes | RFC 3339 time. |

#### ConnectAccountRequest

| Field | Type | Required | Meaning |
|---|---|---|---|
| `agent` | string | yes | One of `claude-code`, `codex`. |
| `kind` | string | yes | One of `subscription`, `api_key`. |
| `name` | string | yes | 1 to 64 characters (Unicode code points). |
| `credential` | string | yes | 1 to 16384 bytes. |

#### CreateInviteRequest

| Field | Type | Required | Meaning |
|---|---|---|---|
| `role` | string | no | The role the invite gives. One of `member`, `admin`; default `member`. |
| `expires_days` | integer | no | 1 to 30; default `7`. |

#### CreateOrgRequest

| Field | Type | Required | Meaning |
|---|---|---|---|
| `name` | string | yes |  |
| `slug` | string | no |  |
| `url` | string | no |  |
| `owner_id` | string or null | no |  |

#### CreateTaskRequest

| Field | Type | Required | Meaning |
|---|---|---|---|
| `workspace` | string | yes | A workspace's id, else its name. |
| `agent` | string | yes | One of `claude-code`, `codex`. |
| `model` | string | yes | 1 to 128 characters. |
| `prompt` | string | yes | 1 to 100000 bytes; the task's first message. |
| `title` | string | no | 1 to 200 characters. |
| `base_branch` | string | no | The branch the task starts from; the workspace's default branch when absent. |
| `mode` | string | no | The permission mode; auto for claude-code and full for codex when absent. Codex runs in full mode only; one of `auto`, `full`. |

#### CreateTokenRequest

| Field | Type | Required | Meaning |
|---|---|---|---|
| `name` | string | yes | The token's name. |
| `permissions` | array of string | yes | Scope names, from the list under [Authentication](#authentication). |
| `expires` | integer | no | Days until the token expires. One of `0`, `30`, `60`, `90`. |

#### CreateUserRequest

| Field | Type | Required | Meaning |
|---|---|---|---|
| `username` | string | yes |  |
| `email` | string | yes |  |
| `provider` | string | yes |  |
| `provider_id` | string | yes |  |

#### CreatedInvite

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes |  |
| `role` | string | yes | One of `member`, `admin`. |
| `expires_at` | string | yes |  |
| `token` | string | yes | Matches `^[0-9a-f]{64}$`. |
| `url` | string | yes | <external_url>/join/<token>. |

#### CreatedToken

| Field | Type | Required | Meaning |
|---|---|---|---|
| `token_id` | string | no |  |
| `name` | string | no |  |
| `token` | string | no | The token itself, shown only in this answer. |
| `permissions` | array of string | no |  |
| `expires_at` | string or null | no |  |
| `created_at` | string | no |  |

#### Decision

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes |  |
| `kind` | string | yes | One of `plan`, `blocked`, `review_disagreement`, `approval`, `conflict`, `policy`, `main_red`, `origin`, `session_failed`, `session_limit`, `rule`. |
| `task_number` | integer or null | yes | Null for an item's decision. |
| `item_ref` | string or null | yes | Null for a task's decision. |
| `title` | string | yes |  |
| `body` | string | yes |  |
| `options` | array of string | yes | The kind's fixed options. |
| `to` | [Person](#person) | yes |  |
| `state` | string | yes | One of `open`, `answered`, `cancelled`. |
| `created_at` | string | yes | RFC 3339 time. |
| `option` | string | no | Once answered. |
| `comment` | string | no |  |
| `answered_by` | [Person](#person) | no |  |
| `answered_at` | string | no | RFC 3339 time. |

#### DiffComment

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes | Uuid. |
| `path` | string | yes |  |
| `line` | integer | yes | At least 1. |
| `text` | string | yes |  |
| `author` | [UserRef](#userref) | yes |  |
| `created_at` | string | yes | RFC 3339 time. |

#### DoneEntry

An item of the member's that was published: its change (null without one), the commit its landing made, and the tokens its sessions spent (input and output, cache tokens left out). The owner is notified with type item_done, "Item <n> is done", the body "change <c>, commit <sha7>, <t> tokens" and the link /items/<n>.

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes | The inbox entry's id. |
| `item_number` | integer | yes |  |
| `change` | object or null | yes |  |
| `change.number` | integer | yes |  |
| `change.url` | string | yes |  |
| `commit` | string | yes |  |
| `tokens` | integer | yes | At least 0. |
| `created_at` | string | yes | RFC 3339 time. |

#### Error

| Field | Type | Required | Meaning |
|---|---|---|---|
| `error` | object | yes |  |
| `error.code` | integer | yes |  |
| `error.message` | string | yes |  |

#### Event

One recorded change. A task's event carries task_number, a workspace's workspace_id. The data by type: task.created {number, title, workspace {id, name}}; task.state {from, to}; task.transcript {seq, kind, author, data}; task.message {id, state}; task.archived {number, from}; workspace.state {workspace_id, from, to, reason}; item.created, the item; item.state {number, from, to, hold, event}; item.reassigned {number, owner {id, username}}. Every member sees the item events.

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | integer | yes |  |
| `at` | string | yes | RFC 3339 time. |
| `type` | string | yes |  |
| `task_number` | integer | no |  |
| `workspace_id` | string | no |  |
| `data` | object | yes |  |

Besides these, each notification of a member is an event `notification.<type>` with the data `{id, type, title, body, link, browser}`, sent to that member only.

#### GuardVerdict

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes |  |
| `kind` | string | yes | One of `none`, `push`, `network`, `write`. |
| `state` | string | yes | One of `held`, `asked`, `allowed`, `refused`. |
| `by` | string | yes | Mode, rules, reviewer or the deciding member's username; empty while undecided. |
| `reason` | string | yes |  |

#### InboxAsk

| Field | Type | Required | Meaning |
|---|---|---|---|
| `type` | string | yes | One of `request`, `decision`. |
| `id` | string | yes |  |
| `task_number` | integer or null | yes |  |
| `item_ref` | string or null | yes |  |
| `kind` | string | yes |  |
| `text` | string | yes | A request's question, a decision's title. |
| `options` | array of string | yes |  |
| `to` | [Person](#person) | yes |  |
| `created_at` | string | yes | RFC 3339 time. |

#### Item

| Field | Type | Required | Meaning |
|---|---|---|---|
| `number` | integer | yes |  |
| `workspace` | object | yes |  |
| `workspace.id` | string | yes |  |
| `workspace.name` | string | yes |  |
| `kind` | string | yes | One of `feature`, `defect`, `change`. |
| `title` | string | yes |  |
| `text` | string | yes |  |
| `state` | string | yes | One of `new`, `planning`, `ready`, `implementing`, `reviewing`, `landing`, `verifying`, `publishing`, `done`, `abandoned`. |
| `hold` | string or null | yes | One of `paused`, `taken_over`, `null`. |
| `owner` | [UserRef](#userref) | yes |  |
| `package` | object or null | yes |  |
| `package.spec_id` | string | no |  |
| `package.spec_name` | string | no |  |
| `package.spec_dir` | string | no |  |
| `package.title` | string | no |  |
| `package.status` | string | no |  |
| `package.head` | string | no |  |
| `branch` | string | yes |  |
| `plan_approval` | boolean | yes |  |
| `mode` | string | yes | Only `full`. |
| `issue` | object | no |  |
| `issue.number` | integer | no |  |
| `issue.url` | string | no |  |
| `source_task` | integer | no |  |
| `parent` | integer | no |  |
| `change` | object | no |  |
| `change.number` | integer | no |  |
| `change.url` | string | no |  |
| `change.node_id` | string | no |  |
| `change.draft` | boolean | no |  |
| `created_at` | string | yes | RFC 3339 time. |
| `updated_at` | string | yes | RFC 3339 time. |

#### KeyMeta

| Field | Type | Required | Meaning |
|---|---|---|---|
| `key_id` | string | no |  |
| `user_id` | string | no |  |
| `created_at` | string | no |  |
| `expires_at` | string or null | no |  |
| `revoked_at` | string or null | no |  |

#### Member

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes |  |
| `username` | string | yes |  |
| `email` | string | yes |  |
| `role` | string | yes | One of `admin`, `member`. |

#### Mention

Found by the pattern (^|[^A-Za-z0-9_.@])@([a-z0-9][a-z0-9_-]*) naming a member, once for each member and text; a member with no role on the task gets it only once its owner answers yes to "Grant <username> watch access to task <n>?". The member is notified with type mention, "<username> mentioned you on task <n>", the excerpt and the link /tasks/<n>.

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes | The inbox entry's id. |
| `task_number` | integer | yes |  |
| `by` | [UserRef](#userref) | yes |  |
| `kind` | string | yes | One of `message`, `note`, `comment`. |
| `excerpt` | string | yes | The text from 100 characters before the '@' to 100 after the mention, with '…' where it was cut. |
| `created_at` | string | yes | RFC 3339 time. |

#### Model

| Field | Type | Required | Meaning |
|---|---|---|---|
| `model` | string | yes | 1 to 128 characters. |
| `provider` | string | no | 1 to 64 characters. |

#### Models

The model of each role a workspace's sessions run; a role left out uses the default.

| Field | Type | Required | Meaning |
|---|---|---|---|
| `planner` | [Model](#model) | no |  |
| `implementer` | [Model](#model) | no |  |
| `reviewer` | [Model](#model) | no |  |

#### Note

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes | Uuid. |
| `subject` | object | yes |  |
| `subject.kind` | string | yes | One of `task`, `item`. |
| `subject.ref` | integer or string | yes | A task's number, or an item's ref. |
| `author` | [UserRef](#userref) | yes |  |
| `text` | string | yes |  |
| `state` | string | yes | One of `pending`, `delivered`. |
| `created_at` | string | yes | RFC 3339 time. |

#### NotificationSettings

| Field | Type | Required | Meaning |
|---|---|---|---|
| `browser` | object | yes | Every notification type, and whether the browser shows it. |
| `webhook` | null or object | yes |  |
| `webhook.url` | string | yes |  |
| `webhook.types` | array of [NotificationType](#notificationtype) | yes |  |
| `webhook.secret` | string | no | Only in the PATCH that set a new url. |

#### NotificationType

A string, one of `request`, `decision`, `answer`, `workspace_red`, `workspace_held`, `checkin_failed`, `mention`, `item_done`, `rule_failed`, `brief`.

#### Offer

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes |  |
| `kind` | string | yes | One of `task`, `item`. |
| `ref` | integer | yes | The task's or item's number. |
| `from` | [Person](#person) | yes |  |
| `to` | [Person](#person) | yes |  |
| `state` | string | yes | One of `open`, `accepted`, `declined`, `withdrawn`. |
| `created_at` | string | yes | RFC 3339 time. |
| `decided_at` | string | no | RFC 3339 time. |

#### Org

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | no |  |
| `name` | string | no |  |
| `slug` | string | no |  |
| `url` | string | no |  |
| `owner_id` | string or null | no |  |
| `status` | string | no |  |
| `created_at` | string | no |  |
| `updated_at` | string | no |  |

#### OrgMember

| Field | Type | Required | Meaning |
|---|---|---|---|
| `org_id` | string | no |  |
| `user_id` | string | no |  |
| `username` | string | no |  |
| `email` | string | no |  |
| `role` | string | no |  |
| `created_at` | string | no |  |

#### PendingInvite

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes |  |
| `role` | string | yes | One of `member`, `admin`. |
| `expires_at` | string | yes |  |

#### Person

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes |  |
| `username` | string | yes |  |

#### ProtectRule

A path rule: a glob (`**` matches across directories) and either an approver, a member's id, or block true. Its refusals are 400 "give either approver or block", "approver must be a member", "glob is required" or "glob <glob> is not a valid pattern", prefixed "protected[<i>]: " in a registration.

| Field | Type | Required | Meaning |
|---|---|---|---|
| `glob` | string | yes |  |
| `approver` | string | no |  |
| `block` | boolean | no |  |

#### ProtectedPath

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes |  |
| `glob` | string | yes |  |
| `approver_id` | string or null | yes |  |
| `block` | boolean | yes |  |
| `origin` | string | yes | One of `outpost`, `hub`. |
| `rule` | string | no | The hub rule's name, for a path of the hub's own policy. |

#### Provider

| Field | Type | Required | Meaning |
|---|---|---|---|
| `name` | string | no | The provider's name, to send as `provider` to `POST /auth/callback`. |
| `authorize_url` | string | no |  |

#### Record

Write the answer down as a rule: an ADR at docs/adr/<NNNN>-<slug>.md (the next number neither the default branch nor another open rule holds), a line of .specs/steering.md, or docs/decisions/<YYYY-MM-DD>-<slug>.md (-2, -3 and on when that file is taken), on a branch rule-<id> from the workspace's default branch, through a change its author approves with a rule decision.

| Field | Type | Required | Meaning |
|---|---|---|---|
| `form` | string | yes | One of `adr`, `steering`, `decision`. |

#### RegisterWorkspaceRequest

| Field | Type | Required | Meaning |
|---|---|---|---|
| `name` | string | yes | Matches `^[a-z0-9][a-z0-9-]{0,62}$`. |
| `hub` | string | yes | One of `parley`, `github`, `gitlab`, `git`. |
| `repo` | string | yes | A Parley workspace slug, a GitHub owner/name, a GitLab project path (group/sub/project), or a Git clone URL. |
| `hub_url` | string | no | Parley's base URL, required for parley; GitHub's API base URL, https://api.github.com when left out; GitLab's API base URL, https://gitlab.com/api/v4 when left out, from which the clone URL is derived (the URL without /api/v4, plus /<repo>.git; a project whose http_url_to_repo differs is refused with 400 "GitLab clone URL <http_url_to_repo> differs from <derived>; set hub_url to the instance's /api/v4"); refused for git with 400 "hub_url applies to parley, github and gitlab". |
| `default_branch` | string | yes |  |
| `health_command` | string | yes | Run with sh -c on a clone of the default branch. |
| `health_timeout_s` | integer | no | 1 to 3600; default `600`. |
| `image` | string | yes | An OCI image holding git and sh. |
| `credential` | string | no | The hub's token, required for parley, github and gitlab (a GitLab personal, project or group access token, sent in PRIVATE-TOKEN and to git as Basic oauth2:<token>), optional for git; never shown again. |
| `credential_user` | string | no | The user name of a Git credential sent as HTTP Basic; refused for parley, github and gitlab; default `git`. |
| `protected` | array of [ProtectRule](#protectrule) | no |  |
| `adopt_policy` | boolean | no | Parley only; writes Outpost's checks into the policy's default and every rule that does not block. |
| `accept_weak_policy` | boolean | no | GitHub and GitLab only (else 400 "accept_weak_policy applies to github and gitlab"); allows work items although the hub's policy lacks Outpost's checks, and is audited. GitLab's policy is always weak: its work items need it, and a project that does not merge with merge commits allows none even with it. |
| `models` | [Models](#models) | no |  |

#### Request

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes |  |
| `task_number` | integer | yes |  |
| `kind` | string | yes | One of `question`, `choice`, `confirm`. |
| `question` | string | yes |  |
| `options` | array of string | yes | [yes, no] for confirm, [] for a question. |
| `to` | [Person](#person) | yes |  |
| `state` | string | yes | One of `open`, `answered`, `cancelled`. |
| `created_at` | string | yes | RFC 3339 time. |
| `answer` | string | no | Once answered. |
| `answered_by` | [Person](#person) | no |  |
| `answered_at` | string | no | RFC 3339 time. |

#### Rule

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | integer | yes |  |
| `form` | string | yes | One of `adr`, `steering`, `decision`. |
| `path` | string | yes |  |
| `branch` | string | yes |  |
| `change` | object or null | yes |  |
| `change.number` | integer | no |  |
| `change.url` | string | no |  |
| `change.node_id` | string | no |  |
| `state` | string | yes | One of `proposed`, `approved`, `landed`, `discarded`. |
| `reason` | string | yes |  |
| `commit` | string | yes |  |
| `text` | string | yes |  |
| `task_number` | integer or null | yes |  |
| `item_ref` | string | no |  |
| `author` | [Person](#person) | yes |  |
| `created_at` | string | yes | RFC 3339 time. |

#### Secret

A secret; never its value.

| Field | Type | Required | Meaning |
|---|---|---|---|
| `name` | string | yes |  |
| `updated_at` | string | yes | RFC 3339 UTC with milliseconds. |

#### SecretList

| Field | Type | Required | Meaning |
|---|---|---|---|
| `secrets` | array of [Secret](#secret) | yes | Ordered by name. |

#### SendMessageRequest

| Field | Type | Required | Meaning |
|---|---|---|---|
| `text` | string | yes | 1 to 100000 bytes. |
| `mode` | string | no | One of `queue`, `steer`; default `queue`. |

#### SessionPreview

| Field | Type | Required | Meaning |
|---|---|---|---|
| `account` | object | yes |  |
| `account.source` | string | yes | One of `own`, `team`. |
| `account.id` | string | yes |  |
| `account.agent` | string | yes | One of `claude-code`, `codex`. |
| `account.kind` | string | yes | One of `subscription`, `api_key`. |
| `account.name` | string | yes |  |
| `secrets` | array of string | yes | The names of the secrets the session would receive. |

#### SetRoleRequest

| Field | Type | Required | Meaning |
|---|---|---|---|
| `role` | string | yes | The member's new team role. One of `admin`, `member`. |

#### SetSecretRequest

| Field | Type | Required | Meaning |
|---|---|---|---|
| `value` | string | yes | 1 to 65536 bytes. |

#### SetTeamSecretRequest

| Field | Type | Required | Meaning |
|---|---|---|---|
| `value` | string | yes | 1 to 65536 bytes. |
| `workspaces` | array of string | no | The workspaces, by id or name, whose sessions receive the secret; stored as their ids. Left out, the stored list is kept; [] gives it to every workspace. |

#### SignInRequest

| Field | Type | Required | Meaning |
|---|---|---|---|
| `provider` | string | yes | A provider's name, as `GET /auth/providers` lists it. |
| `code` | string | yes | The authorization code the provider returned. |
| `redirect_uri` | string | yes | The redirect URI the authorization used. |
| `expires` | integer | no | Days until the API key expires; 0 never. Default 90; one of `0`, `30`, `60`, `90`. |

#### SignInResponse

| Field | Type | Required | Meaning |
|---|---|---|---|
| `user` | [User](#user) | no |  |
| `api_key` | [APIKey](#apikey) | no |  |

#### Stats

| Field | Type | Required | Meaning |
|---|---|---|---|
| `from` | string | yes | RFC 3339 time. |
| `to` | string | yes | RFC 3339 time. |
| `days` | integer | yes |  |
| `tasks` | object | yes |  |
| `tasks.created` | integer | no |  |
| `tasks.finished` | integer | no |  |
| `items` | object | yes |  |
| `items.created` | integer | no |  |
| `items.done` | integer | no |  |
| `items.abandoned` | integer | no |  |
| `items.reverted` | integer | no |  |
| `landings` | integer | yes |  |
| `tokens` | object | yes |  |
| `tokens.input` | integer | no |  |
| `tokens.output` | integer | no |  |
| `by_member` | array of object | yes |  |
| `by_member[].user` | object | no |  |
| `by_member[].user.id` | string | no |  |
| `by_member[].user.username` | string | no |  |
| `by_member[].tokens` | object | no |  |
| `by_member[].tokens.input` | integer | no |  |
| `by_member[].tokens.output` | integer | no |  |

#### Task

| Field | Type | Required | Meaning |
|---|---|---|---|
| `number` | integer | yes |  |
| `title` | string | yes |  |
| `workspace` | object | yes |  |
| `workspace.id` | string | yes |  |
| `workspace.name` | string | yes |  |
| `base_branch` | string | yes |  |
| `branch` | string | yes | Outpost/<number>. |
| `agent` | string | yes | One of `claude-code`, `codex`. |
| `model` | string | yes |  |
| `owner` | string | yes | The owner's user id. |
| `state` | string | yes | Queued while as many tasks are awake (starting, working or idle) as the awake limit allows; asleep when its container was removed for idleness, its volume kept, until a message, a preview, the terminal, a check-in or a CI result wakes it; failed when a start failed; held when a person took it over: no session runs, nothing wakes it and its messages wait until it is resumed. A held task does not count against the awake limit; one of `queued`, `starting`, `working`, `idle`, `asleep`, `failed`, `archived`, `held`. |
| `failure` | string or null | yes | Why the last start failed; null unless failed. |
| `scripts` | array of [TaskScript](#taskscript) | yes | The workspace scripts the latest start ran, in order. |
| `created_at` | string | yes | RFC 3339 time. |
| `archived_at` | string or null | yes | RFC 3339 time. |
| `files_deleted_at` | string or null | yes | When the volume of the task, archived more than 30 days before, was deleted; RFC 3339 time. |
| `idle_timeout_m` | integer | yes | Minutes after its last turn the idle task may sleep; 5 for a new task; one of `5`, `10`, `15`, `30`. |
| `mode` | string | yes | The permission mode; in auto the guard holds the agent's risky actions; one of `auto`, `full`. |
| `status` | string | no | The task's status for the caller: Finished when archived, Failed when failed, for a held task Needs you for its holder and Waiting on <holder> for anyone else, Needs you when an open request or decision of the task is addressed to the caller, Waiting on <username> when the oldest open one is addressed to someone else, Queued when queued, Working when starting or working, else Idle. |
| `role` | string | no | The caller's role on the task, in the list of the tasks shared with them only; one of `watcher`, `driver`. |
| `held_by` | string or null | no | The user id of the member who took the held task over; null unless held. |
| `parent` | object | no | The task that spawned this one; absent for a task a person created. |
| `parent.kind` | string | yes | Only `task`. |
| `parent.number` | integer | yes |  |
| `base_sha` | string | no | The commit a spawned task started from; absent with parent. |

A task created with `for` (see `POST /tasks`) is in the state `offered` until its member accepts it; the OpenAPI document's list of states leaves it out.

#### TaskAccess

| Field | Type | Required | Meaning |
|---|---|---|---|
| `general` | string | yes | One of `private`, `team_watch`, `team_drive`. |
| `grants` | array of object | yes |  |
| `grants[].user` | object | yes |  |
| `grants[].user.id` | string | yes |  |
| `grants[].user.username` | string | yes |  |
| `grants[].role` | string | yes | One of `watcher`, `driver`. |

#### TaskDiff

| Field | Type | Required | Meaning |
|---|---|---|---|
| `base` | string | yes | The base branch. |
| `merge_base` | string | yes | The commit the branch and origin's base branch last shared. |
| `files` | array of object | yes | By path; a renamed file by its new path. |
| `files[].path` | string | yes |  |
| `files[].status` | string | yes | One of `added`, `modified`, `deleted`, `renamed`. |
| `files[].additions` | integer | yes |  |
| `files[].deletions` | integer | yes |  |
| `patch` | string | yes | The unified diff, cut at 1 MiB. |
| `truncated` | boolean | yes | Set when the patch was longer than 1 MiB. |
| `snapshot_at` | string or null | yes | When the snapshot was taken; null for a live diff; RFC 3339 time. |

#### TaskMessage

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes | Uuid. |
| `text` | string | yes |  |
| `mode` | string | yes | As sent; one of `queue`, `steer`. |
| `state` | string | yes | One of `queued`, `delivered`, `cancelled`, `withdrawn`. |
| `author` | string | yes | The sender's user id. |
| `created_at` | string | yes | RFC 3339 time. |

#### TaskScript

| Field | Type | Required | Meaning |
|---|---|---|---|
| `name` | string | yes | One of `setup`, `resume`. |
| `exit_code` | integer | yes | 124 for a script stopped after 30 minutes. |
| `output_tail` | string | yes | The last 200 lines of its output. |

#### Team

| Field | Type | Required | Meaning |
|---|---|---|---|
| `name` | string | yes |  |
| `members` | array of [Member](#member) | yes |  |

#### TeamSecret

A team secret; never its value.

| Field | Type | Required | Meaning |
|---|---|---|---|
| `name` | string | yes |  |
| `updated_at` | string | yes | RFC 3339 UTC with milliseconds. |
| `workspaces` | array of string | yes | The ids of the workspaces the secret is limited to; [] for every workspace. |

#### TeamSecretList

| Field | Type | Required | Meaning |
|---|---|---|---|
| `secrets` | array of [TeamSecret](#teamsecret) | yes | Ordered by name. |

#### ThreadEntry

| Field | Type | Required | Meaning |
|---|---|---|---|
| `type` | string | yes | One of `note`, `comment`, `mention`. |
| `id` | string | yes |  |
| `author` | [UserRef](#userref) | yes |  |
| `text` | string | yes |  |
| `created_at` | string | yes | RFC 3339 time. |
| `path` | string | no | A comment's. |
| `line` | integer | no | A comment's. |
| `state` | string | no | A note's; one of `pending`, `delivered`. |
| `mentioned` | [UserRef](#userref) | no |  |

#### Token

| Field | Type | Required | Meaning |
|---|---|---|---|
| `token_id` | string | no |  |
| `name` | string | no |  |
| `permissions` | array of string | no |  |
| `expires_at` | string or null | no |  |
| `created_at` | string | no |  |
| `revoked_at` | string or null | no |  |

#### TranscriptEvent

| Field | Type | Required | Meaning |
|---|---|---|---|
| `seq` | integer | yes | At least 1. |
| `at` | string | yes | RFC 3339 time. |
| `kind` | string | yes | One of `user`, `agent`, `tool`, `result`, `script`, `notice`, `guard`, `turn`. |
| `author` | string or null | yes | The sender's user id for a user event; null for the others. |
| `data` | object | yes | The kind's fields and no others: user {text, mode}; agent {text}; tool {name, input} for a call or {tool_use_id, output} for its result, the output cut to 65536 bytes; result {is_error, subtype, duration_ms}; script {name, exit_code, output_tail}; notice {text}; guard {id, kind, summary, state: held} when the guard holds a risky action, then {id, state: asked, request_id, reason} when its owner is asked, and {id, state: allowed or refused, by, reason} when it is decided; turn {by: {id, username} or null, account: {id, kind, team}} before each turn, by the member whose message, comment or answer started it (null for the prompt and Outpost's own messages), on the account it runs on: a Driver's message or comment runs on the Driver's own account for the task's agent, else a team key; every other turn on the owner's. |

#### TranscriptPage

| Field | Type | Required | Meaning |
|---|---|---|---|
| `events` | array of [TranscriptEvent](#transcriptevent) | yes |  |
| `next_after` | integer or null | yes | The sequence number to continue after; null when no later event exists. |

#### UpdateOrgRequest

| Field | Type | Required | Meaning |
|---|---|---|---|
| `name` | string or null | no |  |
| `url` | string or null | no |  |

#### UpdateUserRequest

| Field | Type | Required | Meaning |
|---|---|---|---|
| `full_name` | string or null | no |  |

#### User

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | no |  |
| `username` | string | no |  |
| `email` | string | no |  |
| `full_name` | string or null | no |  |
| `role` | string | no | One of `admin`, `user`. |
| `status` | string | no |  |
| `provider` | string | no |  |
| `provider_id` | string | no |  |
| `created_at` | string | no |  |
| `updated_at` | string | no |  |

#### UserRef

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes |  |
| `username` | string | yes |  |

#### Workspace

| Field | Type | Required | Meaning |
|---|---|---|---|
| `id` | string | yes |  |
| `name` | string | yes |  |
| `hub` | string | yes | One of `parley`, `github`, `gitlab`, `git`. |
| `repo` | string | yes |  |
| `hub_url` | string | yes | Empty for git. |
| `default_branch` | string | yes |  |
| `health_command` | string | yes |  |
| `health_timeout_s` | integer | yes |  |
| `image` | string | yes |  |
| `state` | string | yes | One of `green`, `red`, `held`. |
| `state_reason` | string | yes |  |
| `guarantee` | string | yes | Who can land a change without Outpost's checks on the hub (parley; github and gitlab; git in that order); one of `nobody can bypass the policy`, `people with admin rights can bypass it`, `anyone with push rights can bypass it`. |
| `items_allowed` | boolean | yes |  |
| `items_reason` | string | yes | Empty when work items are allowed, else why not ("branch protection does not require Outpost's checks", "GitLab project must use merge commits"); "an Admin accepted the weak policy" when weak_policy, except on a GitLab project that does not merge with merge commits, which keeps that reason. |
| `weak_policy` | boolean | yes |  |
| `required_checks` | array of string | yes | The checks the hub's policy is asked to require: outpost-gate, outpost-review and outpost-release on parley; on github the three while the branch protection lacks them, as the last policy check found, and empty once it requires them; the three always on gitlab; empty for git. |
| `policy_advice` | string | yes | What to set on the hub's side: on gitlab "turn on 'Pipelines must succeed' in the project's merge request settings", empty on every other hub. |
| `capabilities` | object | yes |  |
| `capabilities.issues` | [Capability](#capability) | yes |  |
| `capabilities.ci` | [Capability](#capability) | yes |  |
| `capabilities.forks` | [Capability](#capability) | yes |  |
| `protected_paths` | array of [ProtectedPath](#protectedpath) | yes | The rules Outpost wrote (origin outpost), in the order they were made, then on Parley one entry per path of each rule of the hub's own policy not named outpost-* (origin hub, id "hub:<rule name>"), as last read from the hub: reading the workspace does not call it. |
| `models` | [Models](#models) | yes |  |
| `paused` | boolean | yes |  |
| `allowed_hosts` | array of string | yes |  |
| `spec` | object | yes | What Outpost last found of the default branch's spec root and of the image's speca: on registering, on a recheck, and on every item session's start. |
| `spec.root` | boolean | yes | Whether the default branch holds .specs/. |
| `spec.version` | string or null | yes | Speca --version's version; null when none was found. |
| `spec.supported` | boolean | yes | Whether item sessions can run: a version >= 1.6.3, < 2.0. |
| `spec.problem` | string | yes | Empty when supported; else why not, such as "spec <version> is not supported; supported: >= 1.6.3, < 2.0" or "spec not found in the workspace image". |
| `warnings` | array of string | yes |  |

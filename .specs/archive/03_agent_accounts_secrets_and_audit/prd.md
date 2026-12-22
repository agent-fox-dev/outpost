---
spec_id: "03"
spec_name: "agent_accounts_secrets_and_audit"
title: "Connect agent accounts, keep secrets and record the audit log"
status: "archived"
created_at: "2026-12-19T16:58:13Z"
intent_hash: "6514767b1a135655a3f1e2af82f7e6b26db982e37db912cf427b80bd10772ca2"
contract_hash:
  requirements.json: "f1330d24626d67138a51027f31856b89792e4ee6f7ca6a95f195dc4cedfa9bff"
  tasks.json: "dd4ac5d4f784203e6540eaa0cfb38e9e79694824b506a7e012b163c77b8c9bb7"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---

# Connect agent accounts, keep secrets and record the audit log

## Intent

An agent session needs an account to run on and the secrets its work needs,
and a team needs to trust that neither leaks to someone it does not belong
to. This package lets members connect their own agent accounts and keep
personal secrets, lets Admins add team API keys and team secrets that every
member can use, keeps every saved credential encrypted and never shows it
again, decides which account and which secrets a member's session would
receive, and records who changed the team's access and secrets in an audit
log that Admins read.

## Goals

- A member connects a Claude Code or Codex account, a personal subscription
  or an API key, in one call, and no later call shows the saved credential.
- An Admin adds a team API key for an agent, and every member without an
  account of their own for that agent can run on it; a subscription is never
  usable by anyone but its owner.
- A member keeps personal secrets and an Admin keeps team secrets; what a
  member's session would receive (the account and the secret names) is one
  call away.
- No credential or secret value is stored in the database in plain text;
  a server whose secret key is missing while encrypted values exist refuses
  to start.
- Every change to the team's access, keys and secrets has an audit entry
  naming who made it, readable by Admins for one year.

## Non-goals

- Starting sessions, and injecting the account and secrets into them, which
  records the use of a secret or a team key: `05 task_sessions`. This
  package decides what a session would receive and shows it; it starts
  nothing.
- Scoping a team secret to some workspaces: workspaces do not exist yet.
  `04 workspaces_and_hubs` adds the scope; here every team secret applies to
  every session.
- Audit entries for hand-overs, reassignments, take-overs, spawns, claims and
  decision answers: each is recorded by the package that adds the action
  (`08`, `10`, `11`, `14`), through the audit log this package offers.
- Rotating the secret key, an external key manager, exporting the audit log.
- The web UI's account, secret and audit pages: `16 web_ui`.
- The rest of the MVP PRD, each a package of its own, in order:
  `04 workspaces_and_hubs`, `05 task_sessions`, `06 event_stream_and_mcp`,
  `07 sleep_wake_and_waiting`, `08 requests_decisions_and_notifications`,
  `09 permission_modes`, `10 sharing_driving_and_take_over`,
  `11 work_items_and_planning`, `12 implementation_gate_and_review`,
  `13 landing_verifying_and_publishing`, `14 delegation_and_spawn`,
  `15 rules_brief_and_issues`, `16 web_ui`, `17 gitlab_hub`.

## Background

Package `02_server_team_and_sign_in` is implemented: `outpost serve`
(`cmd/outpost/serve.go`) builds the server in `internal/server/server.go`
on `txsvc/apikit` v0.6.0, mounted at `/api/v1`; the team is one apikit
organization (`internal/team/store.go`); `team.RequireMember` gates the
team's endpoints on membership and `team.RequireAdmin` on the Admin role
(`internal/team/members.go`, `internal/team/admin.go`); invites and member
changes run in transactions in `internal/team/invites.go` and
`internal/team/members.go`; Outpost's tables are created by
`store.Migrate` (`internal/store/schema.go`); its PAT scopes are listed in
`internal/server/scopes.go`; the OpenAPI document is `api/openapi.yaml`,
held to the routes by `TestOpenAPI_MatchesRoutes`; the CLI is
`internal/cli` (`NewRootCommand`, the `call` helper in `team.go`); tests
build servers with `internal/servertest` and run the built binary in
`cmd/outpost/e2e_test.go`.

Nothing stores an agent account, a secret or an audit entry yet.

## Requirements

All the general rules of the MVP PRD hold: errors in apikit's envelope
`{"error": {"code": N, "message": "..."}}`, `401` without a credential,
`403` without the scope or the role, `404` for an unknown id, `400` naming
the field a request breaks, and a refused call changes nothing. The team's
endpoints check, in this order: the credential (401), membership (403 "not
a member of the team"), the PAT scope (403 "insufficient permissions"), the
Admin role where the endpoint needs it (403 "forbidden").

### Agent accounts

A member connects an agent account: the agent (`claude-code` or `codex`),
the kind (`subscription`, the credential a personal subscription's sign-in
leaves, or `api_key`), a name (1–64 characters) and the credential (1 to
16384 bytes). The answer is the account without its credential. A member
lists and removes only their own accounts; another member's account id is
answered `404`. The bootstrap admin token belongs to no member and is
answered `403` on every personal endpoint. Personal endpoints need the PAT
scope `me:manage`.

### Team API keys

An Admin adds a team API key for an agent (name and credential, as above).
A team key is always an API key: a request that names the kind
`subscription` is refused with `400`. Every member lists the team's keys
(without credentials); only an Admin removes one.

The account a member's session runs on, for an agent: the member's own
account for that agent (a subscription before an API key, the newest first
within a kind), else the team's oldest key for that agent, else none, which
a caller answers `409` "connect an account for <agent>". It is never
another member's account. A member reads what their session would run on
with `GET /api/v1/me/session-preview?agent=<agent>`.

### Secrets

A member sets, lists and deletes personal secrets; an Admin sets, lists
and deletes team secrets. A secret's name is an environment variable name
(`^[A-Z_][A-Z0-9_]{0,63}$`) and its value is 1 to 65536 bytes. Setting an
existing name replaces its value. Lists show names and when each was last
set, never values. What a member's session would receive is the member's
personal secrets and every team secret; a personal secret wins over a team
secret of the same name. The session preview lists those names.

### Encryption at rest

The first start creates a 32-byte random secret key in a file `secret.key`
in the configuration directory, readable by its owner only. Every
credential and secret value is stored encrypted with it (AES-256-GCM) and
never returned by any endpoint. A start that finds encrypted values but no
key file exits non-zero with "secret key missing: <path>" and serves
nothing; a key file that is not 32 bytes exits non-zero with "secret key
<path> is not 32 bytes".

### Audit log

Outpost records an audit entry in the same transaction as each change it
audits, so a refused change leaves no entry: invites created, revoked and
accepted; a member's role changed; a member removed; a team key added or
removed; a personal or team secret set or deleted. An entry holds the time,
the actor (a member, or the admin token), the action, the subject and
details that never include a secret value. Admins read the log newest first,
filtered by action, actor and time, at most 500 entries per page (default
100), paging with the id of the last entry seen. Entries older than 365
days are removed at start and every 24 hours.

### The CLI

`outpost accounts add|list|remove`, `outpost team keys add|list|remove`,
`outpost secrets set|list|delete`, `outpost team secrets set|list|delete`,
`outpost session-preview --agent <agent>` and `outpost audit` call these
endpoints; a credential or secret value is read from standard input or
`--from-file`, never from an argument, and an empty value exits with code 2
before any request.

End-to-end: an Admin adds a team key for Codex and a team secret; a member
sets a personal secret and previews a Codex session, which runs on the team
key with both secrets; the Admin reads the audit log and finds both
changes. And: a member connects a Claude Code subscription; another member
previews a Claude Code session and is told to connect an account.

## Design Decisions

1. Values are encrypted with AES-256-GCM under a key file in apikit's
   configuration directory, so the compose volume keeps it with the
   database and no external key manager is needed.
2. Personal endpoints live under `/api/v1/me` and need a new PAT scope,
   `me:manage`, because no scope of `02` covers a member's own credentials.
3. Recording the use of a secret or a team key belongs to `05`, where a
   session receives them; this package's preview records nothing.
4. A team secret applies to every session until `04` adds workspace scopes.
5. Within one agent, a member's subscription is chosen before their API key,
   because a subscription is what its owner pays for already; the team's
   oldest key is chosen so the choice is stable.
6. The CLI never takes a value as an argument, so values stay out of shell
   history and process listings.

## Dependencies

- `02_server_team_and_sign_in` (active, every task done): the server, the
  team, membership and Admin checks, scopes, the OpenAPI document, the CLI,
  the test servers.
- `txsvc/apikit` v0.6.0.

## Verified External API

Read in `~/go/pkg/mod/github.com/txsvc/apikit@v0.6.0`:

- `func ConfigDir() string` (`apikit.go`)
- `func GetAuthInfo(c echo.Context) *AuthInfo`, with `AuthInfo{CredentialType,
  UserID, Role, KeyID, TokenID string; Permissions []string}`
  (`internal/authctx/authctx.go`); `CredentialType` is `admin_token`,
  `api_key` or `pat`
- `func RequirePermission(c echo.Context, resourceType, action string) error`
- `func WriteAPIError(c echo.Context, code int, message string) error`
- `type Permission struct { Resource string; Action string }`

Go's standard library: `crypto/aes`, `crypto/cipher` (`NewGCM`),
`crypto/rand`.

## Glossary

- **agent account**: a member's credential for an agent CLI, a personal
  subscription or an API key.
- **team key**: an API key for an agent, added by an Admin, usable by every
  member.
- **session preview**: what a member's session for an agent would run on
  and receive, shown without starting anything.

---
spec_id: "01"
spec_name: "server_team_and_sign_in"
title: "Start an Outpost server and admit its team"
status: "superseded"
created_at: "2026-12-19T11:13:58Z"
intent_hash: "9d2f4067733778152a4388058c9f97a4854f583f130fdfc69855db4e9b036624"
contract_hash:
  requirements.json: "4814d59391dd09bdb1ac7b7766a487f7793329a2d6738cb030bf3aad8292ba5a"
  tasks.json: "af580b3c696518e59ecb248d0f626378eef52c90cbfe060543b00700560a397b"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---
> **DEPRECATED:** This specification has been superseded by spec 02. Refer to the replacement specification for current requirements.


# Start an Outpost server and admit its team

## Intent

Outpost hands a team's software work to coding agents, and before it can
do that it needs a team: people who are known, who signed in through an
identity provider the team already trusts, and whose authority is clear.
This package starts an Outpost install in one command, gives its operator
the one credential that administers it, admits people to the team only
through an Admin's invite, keeps the team from ever losing its last Admin,
and gives every later capability the same versioned REST API, error shape,
token scopes, documentation and CLI to be built on.

## Goals

- On a host with Docker, `docker compose up` in a checkout starts an
  install whose `GET /healthz` answers `200` and whose log carries the
  bootstrap admin token exactly once; a restart keeps the team and prints
  no new token.
- A person holding an invite link signs in through a configured OAuth
  provider and becomes a member with one accept call.
- Nobody who has neither accepted an invite nor signed in with the bootstrap
  admin email can call any of the team's endpoints.
- The team never has fewer than one Admin, whatever sequence of role changes
  and removals is sent, concurrent ones included.
- Every route the server serves under its API mount point appears in the
  OpenAPI 3.1 document the server serves, and every operation in that
  document is served.
- Every endpoint of this package has an `outpost` CLI command that prints
  the API's JSON with `--json`, exits `0` on success and non-zero with the
  API's message on failure.

## Non-goals

- The rest of the MVP PRD, each a package of its own, in the order they are
  to be implemented: `02 agent_accounts_secrets_and_audit` (agent accounts,
  team API keys for agents, member and team secrets, the audit log);
  `03 workspaces_and_hubs` (Parley, GitHub and plain Git workspaces,
  guarantees, protected paths, workspace state); `04 task_sessions`
  (containers, setup and resume scripts, transcript, messages);
  `05 event_stream_and_mcp` (the resumable event stream, the MCP server,
  session tokens); `06 sleep_wake_and_waiting` (idle stop, wake, check-ins,
  `wait_for_ci`); `07 requests_decisions_and_notifications`;
  `08 permission_modes`; `09 sharing_driving_and_take_over`;
  `10 work_items_and_planning`; `11 implementation_gate_and_review`;
  `12 landing_verifying_and_publishing`; `13 delegation_and_spawn`;
  `14 rules_brief_and_issues`; `15 web_ui`; `16 gitlab_hub`.
- Sending invite links by email or any other channel: the server returns
  the link and the Admin passes it on.
- Rotating the bootstrap admin token, more than one team per install,
  custom roles, SCIM, multi-tenant hosting, billing.
- The web UI pages for sign-in and invite acceptance: `15 web_ui`.
- Phone support, a desktop app, Slack, voice.

## Background

`agent-fox-dev/outpost` holds only its licence, a `.gitignore` for Go and
the MVP PRD (`.specs/prd/01-run-share-and-land-coding-agent-work.md`), of
which this package is the first scope. Every command, endpoint, file and
term below is new.

The server is built on `txsvc/apikit` v0.6.0, read in the module cache.
It already provides, and this package uses unchanged:

- configuration from `config.toml` (`LoadConfig`, with XDG resolution),
  refusing an invalid file with a message;
- the SQLite store (`OpenDatabase`) with users, API keys, personal access
  tokens (PATs), organizations and their members;
- a first-boot bootstrap (`Bootstrap`) that needs an admin email, stores
  the hash of a new admin token, writes the token to `admin_token` beside
  `config.toml` and returns `ErrBootstrapComplete`, and on every later
  start refuses to start while that file still exists; the first user to
  sign in with the admin email gets the role `admin`;
- OAuth sign-in through GitHub, Google or any OpenID Connect provider named
  in the configuration (`GET /auth/providers`, `POST /auth/callback`),
  which creates the user on first sign-in and returns a new API key; a
  provider the configuration does not name answers `400`;
- user roles `user` and `admin`, with `promote`, `demote` and delete
  endpoints that refuse to demote or delete the last active admin (`409`);
- PATs with `resource:action` permissions from a registry the consuming
  server extends (`MountHandlers(db, permissions...)`), expiring after 0,
  30, 60 or 90 days, refusing an unregistered permission with `400`
  "unknown permission: <p>";
- the error envelope `{"error": {"code": N, "message": "..."}}`, `401` for
  a missing or invalid credential, health probes `/healthz`, `/readyz`,
  `/version`;
- an embeddable CLI (`RootCommand`, `LoginCmd`, `TokensCmd`,
  `CLIClientFromCmd`, `CLIHandleError`, `CLIExitCode`) whose client, and
  whose browser login, address the API under the fixed prefix `/api/v1`.

It does not provide invites, a notion of team membership that gates
access, an OpenAPI document of the consuming server's routes, or a check
that lets a PAT act as an Admin: `RequireAdmin` refuses every PAT.

## Requirements

Unless an area says otherwise: every endpoint answers errors in apikit's
envelope `{"error": {"code": N, "message": "..."}}`; an unauthenticated call
gets `401`, a call without the scope or access it needs `403`, an unknown
id `404`, a request that breaks a field's rules `400` naming the field, and
a request that conflicts with the current state `409` naming that state.
A refused call changes nothing. The CLI prints the same message and exits
non-zero.

Constraint: Go, built on `txsvc/apikit` v0.6.0; the store is apikit's
SQLite. Constraint: the server runs on Linux with a Docker engine; the CLI
runs on Linux and macOS, Windows is best effort. Constraint: one
`docker compose up` starts a complete install.

### Server start and bootstrap

The operator starts the server with `outpost serve`. On the first start
against an empty data directory it needs the bootstrap admin email
(`--admin-email`, or `OUTPOST_ADMIN_EMAIL`); it creates the team as one
apikit organization named by `--team-name` (or `OUTPOST_TEAM_NAME`,
default `team`), prints the bootstrap admin token once on stdout, removes
the `admin_token` file apikit wrote, and serves. A later start prints no
token and creates no second team; the token printed on the first start
keeps working.

Failures: a first start with no admin email exits `1` naming
`--admin-email`, prints no token and creates no team; a configuration
apikit refuses (an out-of-range port, unparsable TOML, an OAuth provider
missing its client id) exits `1` with apikit's message on stderr and
listens on no port.

### Sign-in

Members sign in through the OAuth providers the configuration names; the
server answers `POST /api/v1/auth/callback` with the user and a new API
key, as apikit does. A sign-in through a provider the configuration does not
name answers `404` "unknown provider: <name>" and creates no user. The first
person to sign in whose provider-verified email is the bootstrap admin email
becomes a team Admin. A signed-in user who is not a team member gets `403`
"not a member of the team" from every team endpoint; apikit's own endpoints
for their profile, keys and tokens, and the invite accept endpoint, stay
open to them.

### Invites

An Admin creates an invite with `POST /api/v1/team/invites`, optionally
naming its role (`member`, default, or `admin`) and its lifetime in whole
days (`expires_days`, default 7, allowed 1 to 30). The answer is `201` with
the invite's id, role, expiry, its secret token and its link
`<external_url>/join/<token>`; the token is shown only in that answer.
`GET /api/v1/team/invites` lists the pending invites without their tokens;
`DELETE /api/v1/team/invites/{id}` revokes one (`204`).

A signed-in user accepts with `POST /api/v1/invites/{token}/accept`: they
join the team with the invite's role and the invite is used. An invite is
used once.

Failures: a role other than `member` or `admin`, or an `expires_days`
outside 1 to 30, answers `400` naming the field; a token that matches no
invite answers `404`; an invite that has expired, was revoked or was already
used answers `410` naming which; a user who is already a member answers
`409` "already a member of the team" and the invite stays pending; of two
concurrent accepts of one invite exactly one succeeds.

### Team members and roles

Team roles are Admin and Member. `GET /api/v1/team` gives any member the
team's name and its members, each with id, username, email and role, in the
order they joined. An Admin changes a member's role with
`PATCH /api/v1/team/members/{id}` and removes a member with
`DELETE /api/v1/team/members/{id}`: a removed member leaves the team, every
API key and PAT they hold is revoked, and their user record stays.

Failures: removing or demoting the last Admin answers `409` "cannot remove
the last admin"; a Member, a PAT without `team:admin`, or a PAT of a user
who is not an Admin calling an Admin endpoint answers `403`; a role other
than `admin` or `member` answers `400` naming `role`; an id that is not a
member answers `404`. Whatever sequence of role changes and removals
arrives, concurrent ones included, the team keeps at least one Admin.

### Scopes and the documented API

Outpost registers its own scopes for PATs: `tasks:read`, `tasks:drive`,
`items:read`, `items:write`, `decisions:answer`, `workspaces:admin`,
`team:admin` and `team:read`. A member creates a PAT carrying any of them;
an unknown scope answers `400` "unknown permission: <scope>". A PAT reaches
an Outpost endpoint only when it carries the scope that endpoint names:
`team:read` to read the team, `team:admin` (and an Admin as its user) to
manage invites and members; otherwise `403` "insufficient permissions".

Every capability is an endpoint under the API mount point `/api/v1`. The
server serves, without credentials, `GET /api/v1/openapi.yaml`: an OpenAPI
3.1 document describing every route the server serves under the mount
point, apikit's included, and nothing it does not serve. A breaking change
requires `/api/v2`.

### The CLI and the install

The `outpost` binary is both the server (`outpost serve`) and the CLI. The
CLI carries apikit's `login`, `user`, `keys` and `tokens` commands and one
command per endpoint of this package: `outpost team show`,
`outpost team invites create|list|revoke`, `outpost invites accept <token>`,
`outpost team members set-role <id> <role>` and
`outpost team members remove <id>`. Each prints a human-readable summary,
or with `--json` the API's response body; it exits `0` on success, `1` with
the API's message when the API answers an error, and `2` with a message
naming the endpoint URL when the server cannot be reached.

`compose.yaml` at the repository root builds the image from the
repository's `Dockerfile`, keeps configuration and data on a named volume,
publishes port 8080 and takes `OUTPOST_ADMIN_EMAIL` from the environment.

End-to-end: the operator runs `outpost serve --admin-email` on an empty
data directory; the server creates the team and prints the token; the
Admin, with that token, runs `outpost team invites create`; a person signs
in through a configured provider and runs `outpost invites accept <token>`;
`outpost team show` lists them as a Member. Then the Admin removes them with
`outpost team members remove`; their old API key answers `401`; the Admin's
attempt to remove the last Admin answers `409`. And: the operator runs
`docker compose up` with `OUTPOST_ADMIN_EMAIL` set; the container log
carries the token once; `GET /healthz` answers `200`; after
`docker compose restart` the same team is served and no new token is
printed.

## Design Decisions

1. REST API first; the CLI and, later, the web UI are clients of the public
   API (from the MVP PRD, decision 6).
2. One PRD for the whole MVP, split into packages; this package is its
   first scope, the server, team and sign-in area (MVP PRD, decision 10).
3. The API is mounted at `/api/v1`, not `/v1`, because apikit's CLI client
   and its browser login address the API under the fixed prefix `/api/v1`;
   the version is still the path's `v1`, and a breaking change is `/api/v2`.
4. One binary, `outpost`: `outpost serve` is the server, every other
   command a client, so an operator installs one file.
5. On apikit's `ErrBootstrapComplete` Outpost reads the token from the
   `admin_token` file, prints it once on stdout, deletes the file and goes
   on to serve, instead of exiting as apikit's own binary does, so that one
   `docker compose up` gives a running install and the token still appears
   exactly once.
6. The team is one apikit organization, created on the first start, named
   by `--team-name` (default `team`); a later start never creates another.
7. Team roles are apikit's user roles: Admin is `admin`, Member is `user`.
   There is one team per install, so the user role is the team role, and
   apikit's last-admin safeguard applies to its own endpoints unchanged.
8. Membership is the team organization's member list. The bootstrap admin
   joins it at their first sign-in; everyone else joins by accepting an
   invite. A signed-in non-member keeps access to apikit's own profile,
   key and token endpoints and to invite acceptance, and nothing else.
9. Invites are single-use, not bound to an email address, and stored as
   the hash of their token; the token and the link are returned once.
   Lifetime defaults to 7 days, allowed 1 to 30.
10. An Admin request is the admin token, the API key of an Admin, or a PAT
    carrying `team:admin` whose user is an Admin. Outpost checks this
    itself because apikit's `RequireAdmin` refuses every PAT.
11. Outpost registers `team:read` beside the MVP PRD's seven scopes, so a
    PAT can read the team without being able to administer it.
12. Removing a member revokes their API keys and PATs and keeps their user
    record, so later audit entries (`02`) can still name them.
13. A sign-in through an unconfigured provider answers `404`, not apikit's
    `400`: Outpost answers the callback for a provider name missing from
    the configuration before apikit's handler runs.
14. The CLI prints a human-readable summary by default and the API's JSON
    body with `--json`, apikit's persistent flag; exit codes are apikit's
    (`0`, `1` for an API error, `2` for a client error).
15. The OpenAPI document is `api/openapi.yaml` in the repository, embedded
    in the binary and served at `GET /api/v1/openapi.yaml` without
    credentials; a test compares it with the routes the server registers,
    both ways.

## Dependencies

- `txsvc/apikit` v0.6.0: the server, configuration, store, bootstrap,
  OAuth sign-in, users, organizations, API keys, PATs and their permission
  registry, the error envelope and the CLI base.
- Docker Engine and Docker Compose, for the install.

## Verified External API

`txsvc/apikit` v0.6.0, read in its source in the module cache (`apikit.go`,
`server.go`, `hook.go`, `cli.go`, `internal/bootstrap/bootstrap.go`,
`internal/oauth/handler.go`, `internal/handlers/users.go`,
`internal/handlers/pat.go`, `internal/cli/login.go`,
`internal/cli/user.go`):

- `func LoadConfig() (*Config, error)`, `func ConfigDir() string`
- `func OpenDatabase(path string) (*DB, error)`;
  `func (d *DB) WithTx(ctx context.Context, fn func(*sql.Tx) error) error`
- `func Bootstrap(ctx context.Context, database *DB, opts BootstrapOptions) error`;
  `type BootstrapOptions struct { AdminEmail string; ResetToken bool }`;
  `var ErrBootstrapComplete`; the token file is `admin_token` in
  `ConfigDir()`
- `func NewServer(cfg *Config, checker HealthChecker) *Server`
- `func (s *Server) APIGroup() *echo.Group`, `func (s *Server) Echo() *echo.Echo`
- `func (s *Server) MountHandlers(database *DB, permissions ...Permission) error`;
  routes registered on the API group before it runs are not behind the auth
  middleware
- `func (s *Server) OnAfterUserCreate(fn AfterUserCreateFunc)`;
  `type AfterUserCreateFunc func(ctx context.Context, tx *sql.Tx, userID, username, email string) error`
- `func (s *Server) Start() error`, `func (s *Server) Addr() string`
- `type Permission struct { Resource string; Action string }`
- `func RequirePermission(c echo.Context, resourceType, action string) error`
- `func GetAuthInfo(c echo.Context) *AuthInfo`;
  `type AuthInfo struct { CredentialType, UserID, Role, KeyID, TokenID string; Permissions []string }`
- `func WriteAPIError(c echo.Context, code int, message string) error`
- `func RootCommand() *cobra.Command`, `func LoginCmd() *cobra.Command`,
  `func UserCmd() *cobra.Command`, `func KeysCmd() *cobra.Command`,
  `func TokensCmd() *cobra.Command`
- `func CLIClientFromCmd(cmd *cobra.Command) (*CLIClient, error)`;
  `func (c *CLIClient) DoRequest(ctx context.Context, method, path string, body any) (any, error)`
- `func CLIPrintResult(cmd *cobra.Command, v any) error`,
  `func CLIHandleError(cmd *cobra.Command, err error) error`,
  `func CLIExecute() error`, `func CLIExitCode(err error) int`
- The CLI client's path prefix is the constant `/api/v1`; it is not
  configurable.
- An unknown OAuth provider at `POST /auth/callback` answers `400`
  "unknown provider: <name>".
- PAT `expires` is 0, 30, 60 or 90 days. **NOT FOUND**: a shorter expiry.

## Glossary

- **team**: the people of one Outpost install, held as one apikit
  organization.
- **member**: a user in the team, with the role Admin or Member.
- **Admin / Member**: the two team roles; an Admin invites and removes
  members and changes their roles.
- **operator**: whoever runs the server process and holds its bootstrap
  admin token.
- **bootstrap admin token**: apikit's break-glass admin credential,
  created on the first start and printed once.
- **bootstrap admin email**: the email whose first sign-in makes its owner
  the team's first Admin.
- **invite**: a single-use, expiring token that admits the signed-in user
  who accepts it to the team with a given role.
- **scope**: a `resource:action` permission a PAT carries.

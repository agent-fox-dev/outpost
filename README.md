# Outpost

Outpost is a server a team runs for its coding-agent work, and the `outpost`
command line that talks to it. This first part starts the server, creates the
team and admits its people: sign-in through an OAuth provider, invites, roles
and personal access tokens. It keeps the agent accounts and secrets a
member's sessions run with, encrypted, and records who changed the team's
access and secrets in an audit log. It registers the team's repositories as
workspaces on their hubs (Parley, GitHub, GitLab or plain Git), after checking each
one in a container, and shows what each hub guarantees. A member hands work
to Claude Code or Codex as a task: each runs on its own branch in a container
of its own, with the member's account and secrets, and keeps a transcript of
everything it did. It is built on
[apikit](https://github.com/txsvc/apikit), which supplies users, API keys,
tokens and organizations; the team is one apikit organization.

## Start a server

```sh
go build -o outpost ./cmd/outpost
outpost serve --admin-email you@example.com --team-name acme
```

| Flag | Environment | Meaning |
|---|---|---|
| `--admin-email` | `OUTPOST_ADMIN_EMAIL` | The bootstrap admin email. Required on the first start. |
| `--team-name` | `OUTPOST_TEAM_NAME` | The team's name, used on the first start only (default `team`). |
| `--engine-socket` | `OUTPOST_ENGINE_SOCKET`, else `CONTAINER_HOST` | The container engine's API socket, `unix:///path` or `tcp://host:port` (default `unix:///run/podman/podman.sock`). |
| `--task-cpus` | `OUTPOST_TASK_CPUS` | The CPUs of each task's container (default 2). |
| `--task-memory-mb` | `OUTPOST_TASK_MEMORY_MB` | The memory of each task's container in MiB (default 4096). |
| `--max-awake` | `OUTPOST_MAX_AWAKE` | How many tasks may have a running container at once (default 40); more wait `queued`. |
| `--spawns-per-day` | `OUTPOST_SPAWNS_PER_DAY` | How many children the team's tasks may spawn in a UTC day (default 50; 0 means the default, a negative value is refused). |
| `--session-url` | `OUTPOST_SESSION_URL` | The URL task sessions reach the server at, for MCP (default `http://host.containers.internal:<port>`). |
| `--task-network` | `OUTPOST_TASK_NETWORK` | The container network every task's container joins, created when missing; the server reaches the tasks' services on it (default `outpost`). |
| `--notify-command` | `OUTPOST_NOTIFY_COMMAND` | A command run with `sh -c` for each workspace turning red or held and each decision, the event as one JSON line on its standard input (default none). |
| `--egress-addr` | `OUTPOST_EGRESS_ADDR` | The address of the egress proxy the tasks' programs reach the network through (default `:3128`). An address that cannot be bound is logged as `egress proxy: <error>; auto sessions get no network` and the server starts without it. |
| `--proxy-gitlab-host` | `OUTPOST_PROXY_GITLAB_HOSTS` (comma-separated) | A self-managed GitLab host the egress proxy gives `GITLAB_TOKEN` to besides `gitlab.com`; the flag repeats (default none). |

An empty flag or variable counts as unset.

On the first start the server creates the team and prints the **bootstrap
admin token** (`ak_admin_…`) once, alone on one line of stdout. Keep it: it
is never shown again. Later starts serve the same team, print no token and
ignore `--team-name`. A first start without an admin email exits with code 1
and a message naming `--admin-email`. Any failure before the server listens
is printed alone on stderr with exit code 1, including apikit's own
configuration errors.

Configuration is apikit's `config.toml`: `$XDG_CONFIG_HOME/config.toml` when
`XDG_CONFIG_HOME` is set, else `./config.toml`; without the file, the server
listens on port 8080 on every interface. The database is
`$XDG_DATA_HOME/apikit.db`, else `./data/apikit.db`. The API is always served
under `/api/v1`, whatever `mount_point` says. Sign-in providers are
`[[oauth.providers]]` entries (`github`, `google`, or `type = "oidc"`).

The first start also creates the **secret key** `secret.key`: 32 random
bytes beside `config.toml`, readable by its owner only (mode 0600). Every
agent credential and secret value is stored encrypted with it (AES-256-GCM).
Keep it with the database (a webhook's signing secret and the egress
proxy's CA key are encrypted with it too): a start that finds encrypted values but no key file exits 1 with `secret key missing: <path>`, and a key file that is not
32 bytes exits 1 with `secret key <path> is not 32 bytes`, before anything
listens. The server never rewrites an existing key file.

The server runs a workspace's health check in containers on Podman, through
its libpod REST API on that socket. At start it pings the engine; one that
does not answer within 5 seconds is logged as `container engine unreachable:
<reason>` and the server serves anyway: only the calls that need the engine
answer 503 until it answers.

`GET /healthz` answers while the server runs, `GET /readyz` once its database
answers, and `GET /api/v1/openapi.yaml` serves the API's OpenAPI 3.1 document
without a credential.

### With podman compose

```sh
OUTPOST_ADMIN_EMAIL=you@example.com podman compose up -d --build
podman compose logs outpost      # holds the bootstrap admin token, once
```

The image runs `outpost serve` with its configuration in `/data/config` (with
`secret.key`) and its database in `/data/data`, on the named volume
`outpost-data`, and publishes port 8080; it holds `git`. compose mounts the
host's Podman socket at `/run/podman/podman.sock`: the rootful socket
`/run/podman/podman.sock` by default, or the one `OUTPOST_PODMAN_SOCKET`
names (such as `$XDG_RUNTIME_DIR/podman/podman.sock` for rootless Podman).
Holding that socket is root on that engine whatever the uid, so the service
runs as uid 0 (which rootless Podman maps to the invoking user) with
`label=disable`; the image itself runs as the non-root user `outpost`. The
service joins the network `outpost`, which compose declares by that name
and task containers join, so the server reaches the tasks' services for
previews. `podman compose restart`, and
`podman compose down` followed by `up`, keep the team and the token; only
`podman compose down -v` removes them. `podman compose` runs
[podman-compose](https://github.com/containers/podman-compose); the image is
built from `Containerfile`.

## The team

- **Sign-in.** `POST /api/v1/auth/callback` with `{provider, code,
  redirect_uri}` returns the user and a new API key. A provider the
  configuration does not name answers 404 `unknown provider: <name>`. The
  first person who signs in with the bootstrap admin email (any letter case)
  joins the team as an Admin; a user the admin token creates with
  `POST /api/v1/users` does not.
- **Members.** Team endpoints answer 403 `not a member of the team` to a
  signed-in user who has not joined. `GET /api/v1/team` lists the team's
  name and its members, in the order they joined, each `admin` or `member`.
- **Invites.** An Admin creates an invite (`POST /api/v1/team/invites`,
  role `member` or `admin`, `expires_days` 1–30, default 7). Its 64-hex token
  and link `<external_url>/join/<token>` are shown once; only the token's
  SHA-256 is stored. A signed-in non-member joins with
  `POST /api/v1/invites/{token}/accept`. An invite can be used once; a
  revoked, used or expired one answers 410, and the admin token cannot join.
  The request log names the accept route, never the token.
- **Roles and removal.** An Admin changes a role with
  `PATCH /api/v1/team/members/{id}` and removes a member with `DELETE`,
  which also revokes every API key and token that member held. The team's
  last Admin can be neither demoted nor removed: 409
  `cannot remove the last admin`.
- **apikit's admin routes** (`/users…`, and `/orgs…` except reading an
  organization and its members) answer only to the bootstrap admin token;
  any other credential gets 403 `only the admin token may call this
  endpoint`.
- **Scopes.** Personal access tokens can carry Outpost's scopes besides
  apikit's: `tasks:read`, `tasks:drive`, `items:read`, `items:write`,
  `decisions:answer`, `workspaces:admin`, `team:admin`, `team:read` and
  `me:manage`. `GET /api/v1/team` and `GET /api/v1/team/keys` need
  `team:read` of a token, as do the workspace reads; the invite, member, team
  key, team secret and audit endpoints need `team:admin`; the workspace
  writes need `workspaces:admin` (and not `team:admin`); the personal
  endpoints under `/api/v1/me` need `me:manage`.

## Agent accounts, secrets and the audit log

Every value below (a credential, a secret) is stored encrypted under the
secret key and no endpoint returns it again.

- **Agent accounts.** A member connects an account with
  `POST /api/v1/me/accounts` and `{agent, kind, name, credential}`: `agent`
  is `claude-code` or `codex`, `kind` is `subscription` (the credential a
  personal subscription's sign-in leaves) or `api_key`, `name` is 1 to 64
  characters and `credential` 1 to 16384 bytes. The answer is 201
  `{id, agent, kind, name, created_at}`. `GET /api/v1/me/accounts` lists the
  caller's own accounts, oldest first; `DELETE /api/v1/me/accounts/{id}`
  removes one (204), and any other id answers 404 `account not found`.
- **Team keys.** An Admin adds an API key every member can run on with
  `POST /api/v1/team/keys` (`{agent, name, credential}`, `kind` `api_key` or
  left out; `subscription` answers 400 `team keys are API keys; a
  subscription belongs to its owner`) and removes it with
  `DELETE /api/v1/team/keys/{id}` (404 `team key not found` for anything but
  a team key). Every member lists them with `GET /api/v1/team/keys`.
- **Secrets.** `PUT /api/v1/me/secrets/{name}` with `{value}` sets a
  member's personal secret, and an Admin sets a team secret with
  `PUT /api/v1/team/secrets/{name}`; both answer 204 and replace an existing
  value. A name matches `^[A-Z_][A-Z0-9_]{0,63}$` and a value is 1 to 65536
  bytes. `GET` on `/api/v1/me/secrets` or `/api/v1/team/secrets` lists
  `{secrets: [{name, updated_at}]}` by name, never a value; `DELETE` removes
  one (204, or 404 `secret not found`). Team secrets are the Admins' alone,
  their list included. A personal secret applies to every session. A team
  secret's PUT may carry `workspaces`, a list of workspace ids or names
  (stored as ids; an unknown one answers 400 `unknown workspace <ref>` and
  stores nothing): the secret then reaches only sessions in those
  workspaces. A PUT without `workspaces` keeps the stored list and `[]`
  makes the secret every workspace's again; the team list shows
  `{name, updated_at, workspaces}`.
- **Session preview.** `GET /api/v1/me/session-preview?agent=<agent>`,
  with `&workspace=<id or name>` for a session in a workspace, answers what a session of the caller's for that agent would run on and
  receive, without starting anything: `{account: {source, id, agent, kind,
  name}, secrets: [names]}`. The account is the caller's own for that agent
  (`source: own`; a subscription before an API key, the newest first), else
  the team's oldest key for it (`source: team`); with neither the answer is
  409 `connect an account for <agent>`. Another member's account is never
  chosen. The secrets are the team secrets for that workspace (those with no
  workspace list and those whose list names it; without `workspace`, only
  those with no list) and the caller's personal ones, a personal secret
  winning over a team secret of the same name. An unknown workspace answers
  404 `workspace not found`.
- **Personal endpoints.** Everything under `/api/v1/me` belongs to a person:
  the bootstrap admin token gets 403 `the admin token has no personal
  accounts or secrets`.
- **Audit log.** Each change to the team's access and secrets records one
  entry in the same transaction, so a refused change records nothing:
  `invite.create`, `invite.revoke`, `invite.accept`, `member.role` (with
  `{from, to}`), `member.remove`, `team_key.add`, `team_key.remove`,
  `secret.set`, `secret.delete` and `workspace.accept_weak_policy`, and
  each change of who holds work or may reach it (see [Handing over and
  spawning](#handing-over-and-spawning)). An entry is `{id, at, actor: {kind, id},
  action, subject: {kind, id}, details}`; the actor is a member
  (`{member, <user id>}`) or the admin token (`{admin_token, ""}`), and no
  entry holds a value. Admins read it with `GET /api/v1/team/audit`, newest
  first, filtered by `action`, `actor` (a user id), `since` and `until`
  (RFC 3339, inclusive), `before` (an entry id) and `limit` (1 to 500,
  default 100); the answer is `{entries, next_before}`, where `next_before`
  is the id to pass as `before` for the next page, or null. Entries older
  than 365 days are removed at start and every 24 hours.

## Workspaces

A workspace is a repository the team keeps on a hub, registered with
Outpost. Every workspace route takes the workspace's id or its name as
`{ref}`. Members read them (`team:read` of a token); registering, changing,
rechecking and protecting need the Admin role and, of a token,
`workspaces:admin`. A member who is not an Admin gets 403 `forbidden`.

- **Registering.** `POST /api/v1/workspaces` with `{name, hub, repo,
  default_branch, health_command, image}` and, as the hub needs them,
  `hub_url`, `credential`, `credential_user`, `health_timeout_s`,
  `protected`, `adopt_policy`, `accept_weak_policy` and `models`:
  - `name` matches `^[a-z0-9][a-z0-9-]{0,62}$` and is unique (409
    `workspace <name> exists`);
  - `hub` is `parley` (`repo` a Parley workspace's slug; `hub_url` and a
    `credential` token required), `github` (`repo` `owner/name`; a token
    required; `hub_url` the API base URL, default `https://api.github.com`),
    `gitlab` (`repo` the project path, `group/project` or deeper; a personal,
    project or group access token required, sent as `PRIVATE-TOKEN` and to
    git as Basic `oauth2:<token>`; `hub_url` the instance's `/api/v4`,
    default `https://gitlab.com/api/v4`) or `git` (`repo` a clone URL; the
    credential optional, sent as HTTP Basic with `credential_user`, default
    `git`). Anything else answers 400 `hub must be parley, github, gitlab or
    git`; `hub_url` on git answers `hub_url applies to parley, github and
    gitlab`;
  - `health_timeout_s` is 1 to 3600, default 600; `image` must hold `git`
    and `sh`;
  - neither `hub_url` nor a `repo` URL may hold a credential (400 `<field>
    must not hold a credential; send it as credential`).

  Every field is checked before any hub or the engine is called. Then four
  checks run in order and the first that fails answers 400 `check <name>
  failed: <reason>` and stores nothing:
  1. `reachable`: the credential reads the repository (`hub answered
     <status>: <message>`, or for plain Git `git ls-remote exited <n>:
     <last line>`). A GitLab project's clone URL is `hub_url` without
     `/api/v4`, plus `/<repo>.git`; a project whose `http_url_to_repo`
     differs answers 400 `GitLab clone URL <http_url_to_repo> differs from
     <clone URL>; set hub_url to the instance's /api/v4`;
  2. `default_branch`: the branch exists and follows origin (`branch <b> not
     found`; on Parley a sync answering `diverged` or `name_conflict` gives
     `<b> diverged from origin` or `<b> has a name conflict on the hub`);
  3. `health`: a first container clones the branch's head into a volume
     with the credential, which reaches git as an `http.extraHeader` through
     `GIT_CONFIG_*` variables; a second container runs `sh -c
     <health_command>` in `/workspace` on that volume without the
     credential. Exit 0 passes; otherwise the reason is `exit code <n>` and
     the last 20 lines of output, `clone: exit code <n>` and the clone's,
     or `timed out after <n> s`. Both containers and the volume are
     removed;
  4. `policy`: see below.

  A workspace that passes answers 201 with the workspace; its credential is
  stored encrypted and never answered. Registering takes as long as the
  health command, at most its timeout.
- **The workspace.** `{id, name, hub, repo, hub_url, default_branch,
  health_command, health_timeout_s, image, state, state_reason, guarantee,
  items_allowed, items_reason, weak_policy, required_checks, policy_advice,
  capabilities, protected_paths, models, paused, warnings}`.
  `policy_advice` is what to set on the hub's side: on GitLab `turn on
  'Pipelines must succeed' in the project's merge request settings`, else
  empty. `GET /api/v1/workspaces`
  answers `{workspaces: [...]}` by name and `GET /api/v1/workspaces/{ref}`
  one (404 `workspace not found`); both answer from Outpost's database
  alone. `warnings` is `["every change lands without a person: no path is
  protected"]` while no path is protected, else `[]`.
- **Landing policy and guarantee.** Outpost's checks are `outpost-gate`,
  `outpost-review` and `outpost-release`. On Parley the policy check passes
  when the policy's default and every rule that does not block require all
  three; with `adopt_policy` Outpost first adds them, with `fresh_checks`,
  under the policy's revision. Without it a policy that lacks them answers
  `check policy failed: the policy does not require outpost-gate,
  outpost-review, outpost-release; register with adopt_policy`. On GitHub
  the check reads the default branch's required status checks: when they
  lack the three, the workspace is still stored, for tasks only
  (`items_allowed` false, `items_reason` `branch protection does not require
  Outpost's checks`, `required_checks` the three), unless the Admin
  registers with `accept_weak_policy`, which is recorded as the audit entry
  `workspace.accept_weak_policy` and shown as `weak_policy`. A protection
  GitHub refuses to show is treated the same way, its `items_reason`
  `branch protection could not be read: <hub's answer>`. On GitLab the
  policy is always weak, since Outpost cannot read whether a pipeline
  must pass: the workspace is stored for tasks only (`required_checks`
  the three) unless the Admin accepts the weak policy, and a project that
  does not merge with merge commits (`merge_method` other than `merge`)
  takes no items even then (`items_reason` `GitLab project must use merge
  commits`). On plain Git the policy is Outpost's own. The `guarantee`
  says who can land without Outpost's checks: Parley `nobody can bypass
  the policy`, GitHub and GitLab `people with admin rights can bypass it`,
  plain Git `anyone with push rights can bypass it`. `adopt_policy`
  applies to parley and `accept_weak_policy` to github and gitlab only.
- **Protected paths.** `POST /api/v1/workspaces/{ref}/protected` with
  `{glob, approver}` (a member's id) or `{glob, block: true}` answers 201
  `{id, glob, approver_id, block, origin: "outpost"}`. `**` matches across
  directories. On Parley the rule is also written first among the hub's
  policy rules as `outpost-<id>`, requiring the three checks and, when
  blocked, `block`. `DELETE /api/v1/workspaces/{ref}/protected?glob=<glob>`
  removes Outpost's rule (and its Parley rule) and answers 204; a glob no
  Outpost rule protects answers 404 `no Outpost rule protects <glob>`.
  `protected_paths` also lists a Parley policy's own rules, read-only, as
  `{id: "hub:<rule>", glob, approver_id: null, block, origin: "hub", rule}`,
  as Outpost last read them. A registration's `protected` list takes the
  same rules.
- **State and recheck.** A workspace's `state` is `green`, `red` or `held`,
  kept across restarts. `POST /api/v1/workspaces/{ref}/recheck` runs the
  four checks again, never adopting a policy: `red` with the failing
  check's message when `reachable`, `default_branch` or `health` fails,
  `held` when a Parley policy no longer requires the checks, else `green`.
  On GitHub it recomputes `items_allowed` from the branch protection, and
  on GitLab from the accepted weak policy and the merge method, keeping an
  accepted weak policy; a GitHub or GitLab workspace is never `held`. A
  recheck whose settings were changed while it ran answers 409 `workspace
  changed during the recheck; recheck it again` and stores nothing.
- **Capabilities and issues.** `capabilities` maps `issues`, `ci` and
  `forks` to `{available, reason}`: everything on Parley; on GitHub and
  GitLab forks are unavailable (`this hub has no forks; task branches are used`); on
  plain Git all three (`plain Git has no issues`, `plain Git reports no
  CI`). `GET /api/v1/workspaces/{ref}/issues` answers the hub's open issues
  `{issues: [{number, title, url}]}` by number, pull requests left out, or
  409 `capability issues unavailable: <reason>`.
- **Settings.** `PATCH /api/v1/workspaces/{ref}` changes `models` (for
  `planner`, `implementer` and `reviewer`, `{model, provider}`, merged role
  by role, `null` removing a role), `health_command`, `health_timeout_s`,
  `image` and `paused`; a field that breaks its rule answers 400 and changes
  nothing.
- **An absent hub or engine.** A hub that does not answer within 10 seconds
  (a Parley sync: 150 seconds) makes only the calls that need it answer 503
  `hub <hub_url or repo URL> unreachable: <reason>`; a hub that answers an
  error when Outpost writes its policy or lists its issues answers 502 `hub
  answered <status>: <message>`. A
  container engine that does not answer makes registering and rechecking
  answer 503 `container engine unreachable: <reason>`. Neither stores
  anything or changes a state.

## Tasks

A task is an agent's session on a branch of a workspace. Reading tasks
needs the PAT scope `tasks:read`, creating and driving them `tasks:drive`.
A task is its owner's until they share it (see
[Sharing, driving and take-over](#sharing-driving-and-take-over)); a
member with no role on it is answered 404 `task not found`.

- **Create.** `POST /api/v1/tasks` with `{workspace, agent, model, prompt}`
  and optionally `base_branch` (default the workspace's default branch),
  `title` (default the prompt's first non-blank line, cut to 200
  characters) and `mode` (see [Permission modes](#permission-modes)). `workspace` is an id or a name; `agent` is `claude-code` or
  `codex`; `model` is 1 to 128 characters, `prompt` 1 to 100000 bytes and
  `title` 1 to 200 characters. A field that breaks its rule answers 400
  naming it, an unknown workspace 404, a base branch the hub lacks 400
  `base branch <branch> not found`, a hub that does not answer 503, and a
  member with no account for the agent (their own or a team key) 409
  `connect an account for <agent>`; none of them creates anything. The
  answer is 201 with the task `{number, title, workspace: {id, name},
  base_branch, branch, agent, model, owner, state, failure, scripts,
  created_at, archived_at, files_deleted_at, idle_timeout_m, mode, status}`. Task numbers are one
  sequence per install, and the branch is `outpost/<number>`.
  `GET /api/v1/tasks` answers the caller's tasks `{tasks: [...]}`, newest
  first, and `GET /api/v1/tasks/{n}` one.
- **The session.** Each task has a volume `outpost-task-<n>` and one
  container of the same name from the workspace's image, with the server's
  CPU and memory limits, in a user namespace of its own (`userns auto`;
  root inside is an unprivileged user on the host), not privileged, with no
  added capability and nothing mounted but its volume at `/outpost`, with
  the option `idmap`. The base branch is cloned into `/outpost/repo` with
  the hub's credential alone, on Parley from the task's fork
  `<workspace>--t<n>`, and checked out as `outpost/<n>`. Scripts and the
  agent run as uid 1000 with `HOME=/outpost/home`. On a new volume
  `.agents/setup` runs, then `.agents/resume`; on every later start only
  `.agents/resume`. Only `.agents/resume` and the agent get the session's
  secrets (a secret named `HOME`, `PATH`, `OUTPOST_*` or like an agent's
  credential variable is left out, with a notice), and each secret given
  and a team key used is recorded in the audit log as `secret.use` or
  `team_account.use`. A script that exits non-zero is shown in the task's
  `scripts` (`{name, exit_code, output_tail}`, its last 200 lines) and the
  transcript, and the task goes on. `POST /api/v1/tasks/{n}/setup` runs
  `.agents/setup` again in the running container (202). Claude Code runs as
  `claude -p --input-format stream-json --output-format stream-json
  --verbose --permission-mode bypassPermissions --model <model>
  --mcp-config <the session's MCP server> --settings <the guard's hook>
  --setting-sources user --session-id <id>` (`--resume <id>` once it has
  run) with
  `ANTHROPIC_API_KEY` or `CLAUDE_CODE_OAUTH_TOKEN`; Codex as `codex exec
  --json --dangerously-bypass-approvals-and-sandbox --model <model>` with
  `OPENAI_API_KEY` (and `CODEX_API_KEY`) or `$HOME/.codex/auth.json`. Each
  holds a placeholder, never the credential (see
  [Credentials and the proxy](#credentials-and-the-proxy)).
- **States.** `queued`, `starting`, `working`, `idle`, `asleep`, `failed`
  or `archived`. While as many tasks are starting, working or idle as
  `--max-awake`, a new task waits `queued` and starts, lowest number first,
  when one is archived or fails. A start whose image cannot be pulled, whose
  container cannot start, or whose fork, clone or checkout fails sets the
  task `failed` with the engine's message; `POST /api/v1/tasks/{n}/retry`
  starts it again (202; 409 `task is not failed`). When the server
  restarts during a turn, the task becomes `idle` with the notice `the
  server restarted during this turn`, and the next message resumes the
  same conversation.
- **Messages.** `POST /api/v1/tasks/{n}/messages` with `{text, mode}`
  (`text` 1 to 100000 bytes, `mode` `queue`, the default, or `steer`)
  answers 201 `{id, text, mode, state, author, created_at}`. To an idle
  task it starts a turn at once (`delivered`); to a busy one it waits
  (`queued`) and is delivered, in order, one per turn. A steered message to
  a working Claude Code agent is written to it during the turn; Codex takes
  messages only between turns (409 `codex takes messages between turns;
  send it queued`). A failed task answers 409 `task failed; retry it
  first`, an archived one 409 `task is archived`.
  `GET /api/v1/tasks/{n}/messages` lists the queued messages, and
  `DELETE /api/v1/tasks/{n}/messages/{id}` withdraws one (204; 409
  `message already delivered`).
- **Transcript.** `GET /api/v1/tasks/{n}/transcript?after=<seq>&limit=<n>`
  (limit 1 to 500, default 200) answers `{events: [{seq, at, kind, author,
  data}], next_after}`, `next_after` null at the end. `kind` is `user`
  `{text, mode}`, `agent` `{text}`, `tool` (`{name, input}` for a call,
  `{tool_use_id, output}` for its result, output cut to 65536 bytes),
  `result` `{is_error, subtype, duration_ms}`, `script` `{name, exit_code,
  output_tail}`, `notice` `{text}` or `guard` (a risky action, see
  [Permission modes](#permission-modes)). The session goes on, and its
  transcript grows, with no client connected.
- **Sleep and wake.** An idle task sleeps once its last turn ended
  `idle_timeout_m` minutes ago (5, 10, 15 or 30; default 5), no client
  acted on it for 15 minutes, and no stream, preview, terminal or
  workspace script holds it. A client action is any request of a person to
  the task's routes, not one made with its session token. Sleeping stops
  the agent, removes the container, keeps the volume, revokes the session
  token, frees its place under `--max-awake` and appends the notice
  `asleep after <m> minutes idle`. A message, a request through a
  preview, a terminal opened, a due check-in or a CI result wakes it: it is queued for a
  start, which runs `.agents/resume` and the services again and appends
  `woken by a message` (`a preview`, `the terminal`, `a check-in`, `a CI
  result`) before what woke it is delivered. Setup on an asleep task
  answers 409 `task is asleep; send it a message to wake it`.
  `PATCH /api/v1/tasks/{n}` `{idle_timeout_m}` changes the timeout (400
  `idle_timeout_m must be 5, 10, 15 or 30`); the same route takes `mode`.
- **Check-ins.** `POST /api/v1/tasks/{n}/checkins` `{at | in_minutes,
  every_minutes, until, note}` schedules a message `Check-in: <note>` from
  `outpost` to the task's agent, once or every `every_minutes` (at least 5)
  until `until` (at most 7 days, the default); it is at most 7 days ahead
  and in the future, and its note is 1 to 2000 characters. It answers 201
  `{id, next_at, every_minutes, until, note, state, created_at}`.
  `GET .../checkins` lists the scheduled ones (`?all=true` every one,
  `{checkins: [...]}`), `DELETE .../checkins/{id}` cancels one (204). A
  check-in that fell due while the server was down is delivered at its
  start; archiving a task cancels its check-ins.
- **CI waits.** `POST /api/v1/tasks/{n}/ci-waits` `{ref}` reads the ref's
  head on the workspace's hub (on Parley in the task's fork) and answers
  201 `{id, ref, sha, state: waiting, started_at}`. Outpost asks the hub
  every minute; when every check completed, the task's agent receives `CI
  for <ref> at <sha7>: passed|failed` and a line `<check>: <conclusion>`
  per check, by name, from `outpost`; after 60 minutes, `No CI result for
  <ref> at <sha7> after 60 minutes`. A newer push to the ref replaces the
  wait with one on the new head (notice `a newer push replaced the wait
  for <sha7>`). No ref answers 400 `ref is required`, plain Git 409
  `capability ci unavailable: plain Git reports no CI`, an unknown ref 400
  `ref <ref> not found`, a hub that does not answer 503.
- **Services and previews.** `.agents/services.yaml` declares `services:
  [{name, command, port}]` (`name` `^[a-z0-9-]{1,32}$`, `port` 1 to 65535,
  optional). On every start, after `.agents/resume`, each command runs in
  the background as uid 1000 in `/outpost/repo` with resume's environment,
  its output in `/outpost/home/.outpost/services/<name>.log`, and the start
  waits up to 5 s for the declared ports. A file that cannot be read or
  breaks a rule starts none, with the notice `services.yaml: <problem>`.
  `GET /api/v1/tasks/{n}/services` answers `{services: [{name, port,
  running}]}` of the last start. `POST /api/v1/tasks/{n}/previews` `{port}`
  answers 201 `{url: "/p/<ticket>/", port, expires_at}`, valid 8 hours;
  every request under the URL, without a credential, is proxied to that
  port in the task's container, holding the task awake and waking it when
  asleep (502 `preview unreachable: <reason>` when the port does not
  answer within 30 s). A port no service declares answers 400 `port <p> is
  not a service of this task`; an unknown or expired ticket, or one whose
  task is archived or whose member left the team or no longer has a role
  on the task, 404 `preview not found`. A session token cannot open a preview or a terminal (403 `a
  session token cannot open previews or terminals`).
- **Terminal.** `POST /api/v1/tasks/{n}/terminal` answers 201 `{url:
  "/t/<ticket>", expires_at}`, usable once within 5 minutes, waking an
  asleep task. A WebSocket on the URL runs a login shell as uid 1000 in
  `/outpost/repo` on a terminal with the session's secrets and
  `TERM=xterm-256color`; binary frames carry input and output, a text
  frame `{"resize": {"cols", "rows"}}` resizes it. It waits up to 60 s for
  the task's container (502 `terminal unavailable: <reason>`); a used,
  expired or unknown ticket answers 404 `terminal not found`.
- **Archive.** `POST /api/v1/tasks/{n}/archive` stops and removes the
  task's container, cancels its queued messages and keeps its volume (200;
  409 `task is archived` the second time). At every start and every 24
  hours the server deletes the volumes of tasks archived more than 30 days
  ago and sets their `files_deleted_at`; the task and its transcript stay
  readable. The same sweep deletes the volumes of items that became done
  or abandoned more than 30 days ago; the item and its thread stay.

## Sharing, driving and take-over

Each member has a role on each task: **owner** for its owner, else the
higher of their grant and the task's general access (`team_watch` makes
every member a watcher, `team_drive` a driver), else none.

- **Watcher** reads the task, its transcript, messages, diff, thread,
  services, check-ins, previews and its events. A Watcher's stream and
  preview requests neither wake the task nor keep it awake.
- **Driver** also sends and withdraws their own messages, sends notes and
  diff comments, answers the task's requests and decisions addressed to
  the owner, stops the agent, opens the terminal, reruns setup, schedules
  check-ins and CI waits, and takes over.
- **Owner** alone changes access, grants, mode and idle timeout, archives,
  retries, withdraws another member's message and asks requests. A
  watcher on a driver's route gets 403 `only a driver can do this`, a
  watcher or driver on the owner's 403 `only the owner can change this`.
  A session token cannot change access or grants, stop, take over,
  resume, or send notes or comments (403 `a session cannot do this`).

- **Access.** `GET /api/v1/tasks/{n}/access` answers `{general, grants:
  [{user: {id, username}, role}]}`; `PUT` with `{general}` (`private`,
  `team_watch` or `team_drive`) sets it, and `PUT` or `DELETE
  /api/v1/tasks/{n}/grants/{user}` (an id or username; `{role}` watcher
  or driver) gives or takes a grant. A member who loses drive access has
  their queued messages cancelled; a running turn finishes. `GET
  /api/v1/tasks?shared=true` lists the tasks shared with the caller, each
  with their `role`.
- **Driving.** A Driver's message or comment runs its turn on the
  Driver's own account for the agent, else a team key, else answers 409
  `connect an account for <agent>`; the owner's own and Outpost's turns
  run on the owner's. Each turn appends a `turn` event `{by: {id,
  username} | null, account: {id, kind, team}}` to the transcript. A
  codex session swaps its credential between turns; a claude session is
  started again with `--resume`.
- **Stop.** `POST /api/v1/tasks/{n}/stop` stops the running turn, waits
  up to 10 s for it to end and answers the task (409 `no turn is
  running`); the transcript notes `stopped by <username>`.
- **Notes.** `POST /api/v1/tasks/{n}/notes` with `{text}` (1 to 10000
  characters) stores a note for the task's next session: when a session
  starts, its pending notes go to the agent first, as one message headed
  `Notes for this session; follow them:` with a `- <username>: <text>`
  line each, ahead of the prompt or queued messages. A note to an asleep
  task wakes it.
- **Diff.** `GET /api/v1/tasks/{n}/diff` answers `{base, merge_base,
  files, patch, truncated, snapshot_at}`: live from the container while
  the task is idle or working, else the snapshot taken when it last slept,
  was taken over or archived (409 `no diff yet` before any). The patch is
  cut at 1 MiB.
- **Comments.** `POST /api/v1/tasks/{n}/comments` with `{path, line,
  text}` stores a review comment and sends the agent `Review comment on
  <path>:<line>: <text>` as a message.
- **Thread.** `GET /api/v1/tasks/{n}/thread` answers `{entries}`, the
  task's notes, comments and mentions, oldest first, each `{type, id,
  author, text, created_at}` with `state` for a note, `path` and `line`
  for a comment and `mentioned` for a mention.
- **Take over.** `POST /api/v1/tasks/{n}/takeover` commits the working
  tree as `wip: taken over by <username>` (when it has changes), pushes
  the branch plainly (no force, `--no-verify`), ends the session and
  holds the task for the caller: `{branch, remote, head}`. A running turn
  answers 409 `a turn is running; stop it first`, a held task 409 `task
  is held by <username>`, and a refused push 502 `push failed: <git's
  message>` with nothing changed. While held, messages queue and
  check-ins and previews do not wake it; the holder's status reads
  `Needs you`, everyone else's `Waiting on <username>`.
- **Resume.** `POST /api/v1/tasks/{n}/resume`, by the holder, the owner
  or a Driver, queues the task; its next session starts from the branch's head on the remote,
  noting `resumed by <username> at <sha7>` (409 `task is not held`).
- **Mentions.** A message, note or comment that names `@<username>` of a
  member, not preceded by a letter, digit, `_`, `.` or `@`, mentions them,
  once per text. A member with a role gets an entry in the inbox's
  `mentions` `{id, task_number, by, kind, excerpt, created_at}` (the
  excerpt runs 100 characters either side, `…` where cut) and a `mention`
  notification. For a member with none the owner is asked `Grant
  <username> watch access to task <n>?`, which only the owner answers:
  yes grants watcher and delivers the mention, no drops it. `DELETE /api/v1/me/mentions/{id}` removes an
  inbox entry; the thread keeps the mention.

## Handing over and spawning

A task or an item changes hands by offer, by an Admin's reassign, or by
being made for someone; a running task can start a child of its own.

- **Offer.** `POST /api/v1/tasks/{n}/offer` or `/items/{n}/offer` `{to}`
  (a member's id or username), by the owner, answers 201 with the offer
  `{id, kind, ref, from: {id, username}, to: {id, username}, state:
  "open", created_at}`; a decided offer also has `decided_at`. The receiver gets a confirm request,
  `Accept task <n> '<title>' from <username>?`, in their inbox. Refusals
  store nothing: 400 `cannot offer to yourself`, 400 `member not found`,
  400 `to must be a member's id or username`, 403 for a session token or a
  member who is not the owner, 409 `an offer is already open`, 409 for an
  archived task or an item that is `done` or `abandoned`.
- **Accept.** A yes makes the receiver the owner in one transaction. The
  previous owner keeps a `driver` grant on a task; the open requests and
  decisions addressed to them are addressed to the receiver; each open
  child task or item the previous owner holds (a spawned task, an item's
  split child), without an open offer of its own, is offered to the
  receiver too. A turn already running finishes on the previous owner's
  account. The next turn runs on the new owner's account, personal secrets
  and session token: the agent is restarted with `--resume`, the task's
  services are restarted, and the repository's `user.name` and `user.email` become the
  new owner's, so their commits carry their name. An item's next session
  uses the new owner's account. If the change cannot be applied, the
  receiver is asked again: `the offer was not applied; answer again`.
- **Decline and withdraw.** A no declines the offer; `POST
  /api/v1/offers/{id}/withdraw`, by the member who made it, withdraws an
  open one (409 `offer is <state>` once decided). Either leaves the owner
  as it was. Taking an item over leaves its open offer open.
- **For someone.** `POST /api/v1/tasks` and `POST /api/v1/items` take
  `for`, a member: the work is created owned by its creator and offered to
  that member in the same transaction. A task waits in state `offered`
  without starting (messages and resume answer 409 `task is offered`) and
  starts on the receiver's account once accepted; declined or withdrawn,
  it is archived with the notice `declined by <username>` or `offer
  withdrawn by <username>`. An item waits unplanned (409 `item is
  offered` on plan) and starts planning once accepted, if it was to; a no
  leaves it new with its creator.
- **Reassign.** `PATCH /api/v1/tasks/{n}` `{owner}`, by an Admin, gives
  the task of a member who left the team to a member, effective at its
  next turn as for an accept. Refusals: 403 `only an Admin can reassign`,
  409 `the owner is still a member; offer it instead`, 409 `task is
  running` while the task is `working` or `starting`. `PATCH
  /api/v1/items/{n}` `{owner}`, by an Admin, gives an item to a member
  whether or not its owner left (403 `only an Admin can reassign an item`,
  409 `a session is running`). Either reassign withdraws the work's open
  offer, recorded as `offer.withdraw` by the Admin.
- **Spawn.** The MCP tool `spawn_task` `{number, brief, workspace?,
  agent?, model?, mode?}` sends `POST /api/v1/tasks/{number}/spawn` with
  the session's own token: only a task's session may spawn (403 `only a
  session may spawn`), and a spawned task may not (403 `a spawned task
  cannot spawn`). The child starts at the head the parent's branch pushed,
  which must be a commit that origin's base branch does not hold (409
  `push a starting commit first`). On a workspace with a spec root (the
  parent's, or another of the same repository, by id or name) the child
  is an item of kind change planning the brief, titled with its first
  non-blank line; on another workspace of the same repository it is a task
  on `outpost/<m>` with the parent's base branch, agent and model unless
  given, and the brief as its prompt (409 `the starting commit is not in
  workspace <name>` for a workspace of another repository). The child is
  owned by the parent's owner. Under an `auto` parent a child task runs
  `auto`; a codex child or any item is refused (409). Under a `full`
  parent the child runs in the mode asked, else codex `full` and Claude
  Code `auto`; an item runs `full`. The answer is 201 `{kind, number,
  parent: {kind: "task", number}, owner: {id, username}, base_sha}`, and
  the task view of a child shows `parent` and `base_sha`.
- **The child's result.** The child's first result goes to the parent as
  a message by outpost, once: `Result of task <m>: <the agent's last
  text>` after the child task's first turn, `Result of item <m>:
  ready|done|abandoned` when the item first reaches one of those states.
- **The limit.** The team may spawn `--spawns-per-day` children a UTC day
  (default 50). Past it, 429 `spawn limit reached; resets at <next UTC
  midnight, RFC 3339>`; a refused spawn takes no place.
- **Audit.** Each of these changes records one entry in its own
  transaction, so a change whose entry fails is not made: `task.access
  {general}`, `task.grant {user, role}`, `task.ungrant {user}`,
  `offer.create`, `offer.accept`, `offer.decline` and `offer.withdraw`
  (subject the offer, `{kind, ref, to}`), `task.reassign` and
  `item.reassign {from, to}`, `task.takeover`, `item.takeover`,
  `task.resume` and `item.give_back` (`{}`), `task.spawn` (subject the
  child, `{parent: {kind, number}, child: {kind, number}}`) and
  `decision.answer {kind, option}`. An accept records `task.grant` for the
  previous owner's driver grant and `offer.create` for each child offered
  on; a mention's grant answered yes records `task.grant`.

## Permission modes

Every agent runs without asking permission inside its container. What a
task's mode decides is whether its **risky actions** wait for a check.

- **The modes.** `auto`, the default for `claude-code`, checks every risky
  action; `full`, the only mode of `codex` (400 `auto mode needs
  claude-code; codex runs in full mode`), checks none. `POST
  /api/v1/tasks` and `PATCH /api/v1/tasks/{n}` take `mode` (400 `mode must
  be auto or full`); a session's own token cannot change it (403 `a
  session cannot change its task's settings`). A change applies from the
  task's next turn.
- **Risky actions.** A tool call is a `push` (a `git push`, a `git config`
  write, `git -c` or a `git remote` change), a `network` action (a request to a host the task may
  not reach) or a `write` (a file written outside `/outpost/repo`, its
  `.git` and `.claude` counting as outside; relative paths are read from
  the directory each `cd` leads to, and a path or `cd` that is not a
  literal counts as a write outside). A host the task may reach is
  `api.anthropic.com`, `api.openai.com`, the host of the workspace's clone
  URL, for Parley, GitHub and GitLab the host of its hub URL (so a GitHub
  workspace allows `github.com` and `api.github.com`; a GitLab one its
  instance's host, which is also its clone URL's), the host of the session URL,
  the workspace's `allowed_hosts`, and each host allowed for the task
  since.
- **The guard.** Each Claude Code tool call first runs `outpost guard`,
  copied into the task's volume, through Claude Code's `PreToolUse` hook.
  The binary is copied again at a session's start whenever its own
  SHA-256 is not the server's. A guard that cannot run (exit code other
  than 0) denies the call with `outpost: the guard could not run`.
  It posts the call to `POST /api/v1/tasks/{n}/guard` with the session
  token, which answers 201 `{id, kind, state, by, reason}`: `allowed` by
  `mode` (in `full`) or by `rules` (no risky action), or `held`. A held
  action is polled with `GET /api/v1/tasks/{n}/guard/{id}?wait=<s>` (at
  most 60) until it is `allowed` or `refused`; the hook then lets the call
  run, or denies it with the reason. The guard retries a server it cannot
  reach for 60 seconds, every 5, then denies. Git's `core.hooksPath` is
  Outpost's own, so each push also runs `outpost guard pre-push`: a ref
  that is not the task's branch pushed to `origin` (or a deleted ref)
  makes the push a risky action, refused with `outpost: push to <branch>
  refused` on stderr and exit code 1; an allowed push runs the
  repository's previous `pre-push` hook, with git's arguments and refs.
  The pre-push check of a `git push` allowed in the same turn passes at
  once.
- **The reviewer, then the owner.** A held action is reviewed by the
  workspace's `models.reviewer` (an Anthropic model), run as `claude -p
  --output-format json --setting-sources user` in the task's container,
  in an empty directory, with the owner's own `claude-code` account and a
  `CLAUDE_CONFIG_DIR` of its own, empty, so that no settings or memory the
  agent wrote into its home reach it. It has 60 seconds. When it allows, the action is `allowed` by `reviewer`.
  Otherwise the owner gets a `confirm` request `Allow <kind>: <summary>?`
  in the inbox, with the reason the reviewer refused, `the reviewer gave
  no verdict`, `the reviewer did not answer within 1m0s`, or `reviewer
  unavailable: <why>` (`the workspace sets no reviewer model`, `the
  reviewer model <m> is not a claude model`, `the owner has no claude-code
  account`). `yes` allows the action, `no` refuses it (`refused by the
  reviewer: <reason>; refused by <username>`, or `refused by
  <username>`), by the owner's username; the agent is sent no message.
  An allowed network action allows its host to the task from then on.
  When the task is archived or fails, its undecided actions are refused
  with `the task ended`; when it sleeps, its agent's run ends on its own
  or the server restarts, with `the session ended`; their requests are
  cancelled.
- **The egress proxy.** Every session's agent, `.agents/resume`, services
  and terminal get `HTTP_PROXY`,
  `HTTPS_PROXY` (and their lower-case forms) set to
  `http://t<n>:<secret>@<session host>:<egress port>` and `NO_PROXY`
  `localhost,127.0.0.1`; `.agents/setup` and the clone get none. The proxy takes `CONNECT` and absolute-URI
  requests. It answers 407 with `Proxy-Authenticate: Basic
  realm="outpost"`, and passes nothing, for missing or wrong credentials
  or those of an archived task. In `full` every host passes. In `auto` a
  host the task may reach passes; any other is a network action, held
  for the reviewer's timeout and 5 seconds more at most, and passes when
  it allows.
  Otherwise the proxy answers 403 `outpost: <host> is not allowed for task
  <n>; request <id> asks <username>`, and the program can try again once
  the owner answers yes. Requests to one host share its undecided action.
  The proxy dials from the server's host, so it never connects to a
  loopback, link-local (such as the cloud metadata address
  `169.254.169.254`) or unspecified address, in either mode. A program
  that ignores the proxy variables reaches the network unchecked: the
  container is the boundary.
- **The transcript.** Each risky action appends `guard` events: `{id,
  kind, summary, state: "held"}`, then `{id, state: "asked", request_id,
  reason}` when the owner is asked, then `{id, state: "allowed" or
  "refused", by, reason}`.
- **Allowed hosts.** `PATCH /api/v1/workspaces/{ref}` takes
  `allowed_hosts`, up to 100 host names or `*.domain` entries (400
  `allowed host <h> must be a host name or *.domain`, `at most 100 allowed
  hosts`), and the workspace view answers them.

## Credentials and the proxy

The agent's credential and the provider secrets stay on the server. A
session gets a placeholder, `outpost:credential:<NAME>`, in their
variables, and the egress proxy puts the value in when a request carries
the placeholder to a host the variable is bound to.

- **Bound hosts.** `ANTHROPIC_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN` (and the
  reviewer's `REVIEWER_` forms) at `api.anthropic.com`, in `X-Api-Key` or
  `Authorization`; `OPENAI_API_KEY`, `CODEX_API_KEY` and
  `CODEX_ACCESS_TOKEN` at `api.openai.com` and `chatgpt.com`;
  `GEMINI_API_KEY` and `GOOGLE_API_KEY` at
  `generativelanguage.googleapis.com` (`X-Goog-Api-Key` or
  `Authorization`); `OPENROUTER_API_KEY` at `openrouter.ai`; `GH_TOKEN`
  and `GITHUB_TOKEN` at `github.com`, `api.github.com` and
  `uploads.github.com`; `GITLAB_TOKEN` at `gitlab.com` and each
  `--proxy-gitlab-host` (`Private-Token` or `Authorization`). Only port
  443 is intercepted.
- **The interception.** A `CONNECT` to a bound host that passes the permission mode's
  host check is answered 200 only once the proxy has reached the host and
  verified its certificate (502 `upstream <host>: <reason>` otherwise).
  The proxy then serves TLS with a certificate of its own CA for the host,
  and replaces a placeholder that is a header's whole value, the
  credential of a `Bearer` or `token` value, or a `Basic` password. A
  placeholder in a header bound elsewhere, or one the task's session does
  not hold, is answered 403 `credential <NAME> is not for <host>` and not
  sent. Every other host is tunnelled untouched, so a placeholder sent
  there leaves as it is. A failed or archived task's placeholders are
  answered with nothing. The proxy logs no value, placeholder or header.
- **The CA.** The first start makes the proxy's CA (ECDSA P-256, ten
  years) and stores it in the database, its key encrypted under the
  secret key. Each session gets `$HOME/.outpost/ca.pem` and
  `$HOME/.outpost/ca-bundle.pem` (the image's own bundle, from
  `/etc/ssl/certs/ca-certificates.crt`, `/etc/pki/tls/certs/ca-bundle.crt`
  or `/etc/ssl/cert.pem`, with the CA appended), named by
  `NODE_EXTRA_CA_CERTS` and by `SSL_CERT_FILE`, `REQUESTS_CA_BUNDLE`,
  `CURL_CA_BUNDLE` and `GIT_SSL_CAINFO`, before any script runs. An image
  with no bundle gets the notice `the image has no CA bundle; only
  Outpost's CA is trusted`.
- **The agent's credential.** Claude Code gets `ANTHROPIC_API_KEY` or
  `CLAUDE_CODE_OAUTH_TOKEN`, a Codex API key `OPENAI_API_KEY` and
  `CODEX_API_KEY`, each as its placeholder. The proxy answers them with
  the account the current turn runs on, so a Driver's turn goes out on the
  Driver's account.
- **Codex's ChatGPT login.** A Codex subscription's credential is the
  `auth.json` of a ChatGPT login. The container gets an `auth.json` with
  the placeholder of `CODEX_ACCESS_TOKEN`, no refresh token, the login's
  account id and an unsigned id token holding the login's email and plan
  claims. The server refreshes the login at
  `https://auth.openai.com/oauth/token` when its access token has less
  than 5 minutes left, once at a time per account, and stores the new
  tokens. A refresh that fails (an answer other than 200, or none within
  10 seconds) goes on with the old token and tells the task, at most once
  an hour: `the ChatGPT login of account <id> could not be refreshed:
  <reason>; reconnect the account`. A stored login that lacks
  `tokens.access_token`, `tokens.refresh_token` or `tokens.account_id`
  fails the start with `codex login: auth.json lacks <field>`.
- **Provider secrets.** A secret named `GEMINI_API_KEY`, `GOOGLE_API_KEY`,
  `OPENROUTER_API_KEY`, `GH_TOKEN`, `GITHUB_TOKEN` or `GITLAB_TOKEN`
  reaches `.agents/resume` and the agent as its placeholder; every other
  secret as its value. Each is audited as `secret.use` as before.
- **The reviewer.** The reviewer runs with `ANTHROPIC_API_KEY` or
  `CLAUDE_CODE_OAUTH_TOKEN` set to
  `outpost:credential:REVIEWER_<variable>` and the proxy and CA
  variables; the proxy answers it with the owner's own claude-code
  credential.

## Work items

A work item is a change the team wants in a workspace, which Outpost plans
into a spec package on a branch of its own before anything is built. Every
member reads every item; reading needs the PAT scope `items:read`, every
other route `items:write` (403 `this token lacks scope items:write`). A
workspace takes items when it allows them (`items_allowed`) and its
default branch holds a spec root: its `spec` is `{root, version,
supported, problem}`, what Outpost last found of `.specs/` and of the
image's `speca` (supported: `>= 1.6.3, < 2.0`; else the problem `spec
<version> is not supported; supported: >= 1.6.3, < 2.0`, or `spec not
found in the workspace image`). Registering and rechecking probe it, and
every item session checks `speca --version` again and records what it
found.

- **Create.** `POST /api/v1/items` with `{workspace, kind}` (`kind`
  `feature`, `defect` or `change`; an absent `workspace` answers 400
  `workspace is required`) and exactly one source: `title` and
  `text` (1 to 200 and 1 to 100000 characters); `issue`, the number of an
  issue of the workspace's hub, whose title and body become the item's (404
  `issue <n> not found`, 409 `no issues on this hub` on plain Git); or
  `package`, the number of a package active on the default branch, which
  makes the item `ready` with that package and its title, without planning
  (404 `package <NN> not found on <branch>`, 409 `package <NN> is <status>,
  not active`). `issue` with `text` answers 400 `give either text or
  issue`, `package` with another source 400 `give only one of text, issue
  and package`. A workspace that takes no items answers 409 with its
  `items_reason`, one without a spec root 409 `initialise spec first`.
  `plan` (default true) starts planning at once; `plan_approval` (default
  true) makes the plan wait for the owner's decision. The item is the
  caller's, numbered across the install, and answers 201 `{number,
  workspace: {id, name}, kind, title, text, state, hold, owner: {id,
  username}, package, branch, plan_approval, mode, issue, source_task,
  parent, change, created_at, updated_at}`.
- **Promote.** `POST /api/v1/tasks/{n}/promote` `{kind, title, plan,
  plan_approval}` makes an item of the caller's own task on its workspace
  (403 `only the owner can change this` for a watcher or driver), its
  `source_task` the task and its text the task's conversation, each user
  and agent text under `## <username>` or `## agent`. A PAT needs
  `tasks:read` and `items:write`.
- **Read.** `GET /api/v1/items?state=&workspace=&mine=` answers `{items}`
  newest first (400 `unknown state <state>`); `GET /api/v1/items/{n}` one
  (404 `item not found`); `GET /api/v1/items/{n}/thread` its notices and
  notes in order, `{entries: [{type, id, text, author, created_at}]}`.
- **States.** An item is `new`, `planning`, `ready`, `implementing`,
  `reviewing`, `landing`, `verifying`, `publishing` and `done`, or
  `abandoned`; it may be held `paused` or
  `taken_over`, and a held item starts no session. `POST
  /api/v1/items/{n}/plan` (a new item), `/pause`, `/resume`, `/abandon`
  and `/give-back` move it, by its owner or an Admin (403 `only the item's
  owner or an Admin can do this`); a move its state or hold does not allow
  answers 409 `item is <state or hold>`. Abandoning stops its session and
  cancels its open requests and decisions, but for the `policy`,
  `main_red` and `origin` decisions, which are about its workspace and
  stay open. A `verifying` or `publishing` item, whose change is on the
  default branch, is not abandoned (409 `item is <state>`), nor is a
  `landing` item while its land call is under way (409 `item <n>'s
  landing is under way`). `PATCH /api/v1/items/{n}`
  `{owner}` reassigns it, an Admin's only (403 `only an Admin can reassign
  an item`), while no session of it runs (409 `a session is running`);
  `mode` takes `full` alone. `POST /api/v1/items/{n}/notes` `{text}` leaves
  a note for its next session. Every member's stream carries
  `item.created` (the item), `item.state` `{number, from, to, hold,
  event}` and `item.reassigned` `{number, owner}`.
- **Planning.** A loop starts each item's due step every 5 seconds. Every
  session of an item runs in a container of the workspace's image on the
  volume `outpost-item-<n>`, behind the egress proxy, as claude-code on
  the owner's account (409 `connect an account for claude-code` when the
  owner has none; an item already planning waits, with the notice
  `planning waits: connect an account for claude-code`). It has no MCP
  configuration and no session token. The planner runs `/af-spec <the
  item's text> --unattended --number <NN> --no-activate --result <file>`
  (with `--defect` for a defect, then the item's pending notes) on the
  branch `item-<n>`; Outpost pushes the branch after the agent ends, in an
  exec of its own with the hub's credential, which the agent never gets. A
  package the planner leaves uncommitted, or no result, fails the session.
  Each session starts from the branch's pushed head, with what an earlier
  session left uncommitted dropped. A scope the planner leaves for later
  becomes a new item of its own, and the notice `split into items <n>,
  ...` is added.
- **Review.** A reviewer session then reads the package and answers a
  verdict: `agree`, or `object` with findings. An objection before the
  third round makes the planner revise the package with the findings
  (`/af-spec <dir> --unattended --findings <file> --no-activate --result
  <file>`) and the reviewer read it again. When the reviewer agrees and
  the item has no `plan_approval`, the package is activated at once.
  Otherwise the owner gets the decision `plan` (`Plan for item <n>:
  <title>`), whose body names the package, the branch, the draft change on
  the hub (a Parley change, a GitHub pull request or a GitLab merge request
  titled `Draft: <title>`; none on plain Git),
  the files it touches, the protected paths among them, the reviewer's
  verdict and the findings left. `approve` activates the package; `revise`
  sends the comment to the planner as a finding; `abandon` abandons the
  item.
- **Activation** runs `speca <NN> --status active` on the branch, commits
  `chore: activate package <NN_name>` as Outpost and pushes it, and the
  item is `ready` with its package `active` at that head. It runs no
  agent and needs no account; run again on a branch whose package is
  already active, it only records it.

### Implementation, gate and review

- **Start.** A loop starts a `ready` item once every package its package
  depends on is finished on the default branch (archived under
  `.specs/archive`, sealed, or with no task `pending` or `in_progress`),
  read with `speca` in a container of the workspace's image; a check that
  fails runs again when the default branch moves, or after a minute; an
  item that waits gets the notice `waiting for package <id>` once per id,
  and `implementation started: every package it depends on is finished`
  when it starts. `POST /api/v1/items/{n}/implement` starts it at once, by
  its owner or an Admin, and answers 202 with the item; refused, changing
  nothing: 409 `item is <hold>` for a held item, `workspace <name> is
  paused`, `an implementer session is already running`, `item is <state>`
  for an item that is not `ready`, and `waiting for package <id>`.
- **Implementer.** The item is `implementing` and its implementer runs
  `/af-impl <spec dir> --unattended --no-merge --result <file>` on the
  branch `item-<n>`. When the result says it pushed, Outpost pushes the
  result's `head` with the hub's credential, then counts only what the hub
  holds: a head past the last version, with no task of the package
  `pending` or `in_progress`, is the next version (notice `version <v>
  counted at <sha7>`), and the item is `reviewing`, whether or not the
  agent left a result. A head that did not move fails the session (`the
  implementer left no result` when there is no result, else `no new
  version on item-<n>`), and so does an open task (`task <id> is not
  done`); a session that ran out of
  turns and left no version raises `session_limit` (retry, abandon,
  take_over). At the first version the item gets its draft change, which
  is then marked ready (a refusal leaves the notice `could not mark the
  change ready: <reason>`); on Parley the version is the change's version
  of that head, asked again before each check report while the hub has
  none.
- **Versions.** `GET /api/v1/items/{n}/versions` answers the versions in
  order, `[{version, sha, hub_version, gate, gate_summary, review,
  review_summary, created_at}]`; `gate` and `review` are `pending`,
  `passed`, `failed`, or `blocked` and `skipped` for a blocked version.
- **Blocked paths.** A version that touches a path a protected path
  blocks is neither gated nor reviewed: the owner gets the decision
  `blocked` (`Version <v> of item <n> touches a blocked path`), its body
  one line `<file>: <glob>` per file. `revise` reworks the item with the
  comment as the finding, `abandon` abandons it, `take_over` hands it to
  its owner.
- **Files touched** are those that differ between the version and its
  merge base with the default branch of the workspace's own repository
  (on Parley, not the fork's).
- **Gate.** Every other version is checked out on the volume and gated
  with `speca <NN> --gate full --timeout <minutes>m` (30 minutes) in a
  fresh state directory. Outpost reports the check `outpost-gate`:
  `pending` with `gate running`, then `passed` with `gate passed`, or
  `failed` with the failing command's tail, `timed out: <tail>` or `gate
  did not run: <reason>`, the last 2000 characters. On Parley it goes on
  the change's version, on GitHub and GitLab as a commit status on the head
  (its description the summary's last 140 characters); plain Git takes none. A
  hub that refuses a report leaves the notice `could not report <check>:
  <reason>`.
- **Review.** A reviewer session then reads the package and the diff from
  the merge base, and answers `{verdict, findings: [{text, file, line,
  criterion}]}`; an answer it cannot read is asked again once, then fails
  the session. Its result is reported as `outpost-review`. When the gate
  passed and the reviewer agrees, the item is `landing` (notice `both
  checks of version <v> passed; the item lands`). Otherwise a rework is
  due with the findings: the gate's (`G<v>-1`, its output the gate's
  summary), the reviewer's (`R<v>-<i>`) and the pending notes (`N<k>`).
  The third objection in a row raises `review_disagreement` (`The reviewer
  objected to item <n> 3 times in a row`): `side_with_reviewer` reworks
  with the version's findings, the gate's among them when it failed, `side_with_implementer` passes the review
  as `accepted by <username>` and lands the item, or reworks the gate's
  findings when the gate failed.
- **Rework.** The item is `implementing` again and runs `/af-impl <spec
  dir> --unattended --rework <findings file> --result <file>`, then is
  counted as above. A rework that changed nothing has the last version
  reviewed again with its replies (`the rework changed nothing; version
  <v> is reviewed again`), unless the gate still fails or the version is
  still blocked, which fails the session.
- **Take over.** `POST /api/v1/items/{n}/takeover`, by its owner or an
  Admin, stops its session, cancels its open decisions, holds it
  `taken_over` and answers `{branch, remote}`, the remote without
  credentials (the fork on Parley).
  `/give-back` then counts what the branch holds: a new head with every
  task done is the next version; the same head is gated and reviewed
  again, or, blocked, asks its owner again; anything else starts the
  implementer.

## Landing, verifying and publishing

Every tick a landing pass runs per workspace, one at a time: it verifies
the landed items, reverts the landings due to be, publishes the verified
ones, then tries the first waiting item in landing order (repair items
first, then by when they moved into landing).

- **When an item lands.** It is `landing` with no hold; the workspace is
  not paused and is `green` (a repair item lands on a red one); the
  policy still requires Outpost's three checks (on GitHub, or a weak
  policy is accepted; on GitLab a weak policy is accepted and the project
  still merges with merge commits, else the workspace is held with that
  reason); no other item holds the workspace's landing (a
  repair item may land while the item it repairs holds it); no item
  before it waits; no approval, `origin`, `conflict` or `policy` decision
  of its landing is open; and the default branch's sync is up to date,
  ahead or fast-forwarded to a tip the health command passed on (a tip
  it has not passed on is checked once first, and a failure turns the
  workspace red and asks every Admin `main_red`). `POST
  /api/v1/items/{n}/land` (owner or Admin; `outpost items land <n>`) reads
  the policy and syncs, then answers 202 with the item and wakes the
  loop, or 409 with the first unmet condition: `item is <state or hold>`,
  `workspace <name> is paused`, `workspace <name> is <state>`, `policy no
  longer requires <check>`, `item <m> is landing`, `item <m> lands
  first`, `waiting for approval by <username>`, `waiting for the <kind>
  decision`, `origin has diverged`, `the sync of <branch> answered
  <result>` or `the health command has not passed on <sha7>`; 502 when the
  hub does not answer.
- **Approval.** On a workspace whose protected paths name an approver,
  the files the version touches since it left the default branch are
  matched against them, and each approver of a match gets an `approval`
  decision naming the files. Every one must approve; `reject` cancels
  the others and reworks the item with the comment as finding `P<k>`;
  `abandon` abandons it. A new version is asked again.
- **The landing.** `outpost-release` is reported passed on the version,
  then exactly that version lands: on Parley the change's land with
  `expected_version`, polled while it runs (75 s in all); on GitHub the
  pull request's merge of the version's sha; on GitLab the merge request,
  its `Draft: ` prefix removed, merged at the version's sha (a pipeline
  still running is read again every 5 s for 60 s, then fails the attempt
  as `pipeline still running`; 406, 409, 422 and a 405 whose merge status
  is a conflict or a needed rebase are a conflict, 401, 403 and any other
  405 a block); on Git a merge commit made
  and pushed by Outpost. The item is `verifying` with the landed commit.
  Each attempt is a row of `GET /api/v1/items/{n}/lands`, `[{item_number,
  version, attempt, result, reason, created_at}]`, `result` one of
  `landed`, `conflict`, `failed` and `policy_blocked`; an item is tried
  at most once a tick. A conflict reworks the item with finding `C<k>-1`
  `landing conflicts with main` (its output the hub's message); the
  second in a row asks the owner `conflict` (`retry`, `abandon`,
  `take_over`). The third failure in a row asks every Admin `origin`
  (`retry`), unless one is open; a conflict or a block ends the row. A
  landing the policy blocks holds a green workspace and asks every Admin
  `policy` (`adopt` and `recheck` on Parley, `recheck` on GitHub, GitLab
  and Git); a repair item blocked on a red workspace waits without asking.
  A land call whose answer is lost is followed by a read of the change
  (Parley's change, GitHub's pull request, GitLab's merge request): a
  change that landed is the
  landing.
- **Verifying.** The health command runs on the landed commit. A pass
  moves the item to `publishing` and makes the commit the workspace's
  healthy head. A failure turns the workspace red, `health failed on
  <sha7>: <reason>`, and makes one repair item, a `defect` of the item's
  owner titled `Repair main after item <n>`, its text the output and the
  landed change, planned at once without a plan decision. While a
  workspace is red only its repair item runs sessions and lands.
- **Repair or revert.** A repair whose health passes turns the workspace
  green and both items go on to `publishing`. A repair whose health fails,
  or that is abandoned by any path, has the landing reverted, the
  repair's own first: on Parley the hub's revert change, on GitHub and
  GitLab a revert commit (`git revert -m 1`) on `revert/<n>` opened as a pull
  request and merged, on Git that commit pushed to the default branch,
  each with the three checks reported passed as `revert of item <n>`.
  The item returns to `planning` with a new plan decision holding the
  health output; `approve` re-creates its branch from the default branch
  with the change re-applied and reworks it with finding `H1` `the
  landing broke main`. When the health command still fails after the
  revert, every Admin is asked `main_red` (`resume` runs it again on the
  tip) and the workspace stays red.
- **Publishing.** The default branch is synced, then pushed to origin
  where the hub keeps a copy (Parley's `POST
  .../branches/{branch}/push`, without force; GitHub, GitLab and Git are origin),
  and the item is `done`. Its owner gets an entry in the inbox section
  `done` and an `item_done` notification. A push that fails, a diverged
  origin or the third failed sync in a row asks every Admin `origin`
  (`retry`), the item staying `publishing` until the answer; a diverged
  origin at landing time asks once and keeps the item `landing`.
- **Tokens.** Each item session records the input and output tokens of
  its agent results; cache tokens are not counted. A done entry sums
  them over the item's sessions.

## Requests, decisions and notifications

- **Requests.** An agent asks a person and goes on: `POST
  /api/v1/tasks/{n}/requests` `{kind, question, options, to}` (its task's
  owner or its session token; a PAT needs `tasks:drive`), or the MCP tool
  `request_human`, answers 201 at once with `{id, task_number, kind,
  question, options, to: {id, username}, state: "open", created_at}`.
  `kind` is `question` (a free answer), `choice` (one of 2 to 10 distinct
  `options`) or `confirm` (`options` are `[yes, no]`). `to` is a member's
  id or username, by default the owner; anyone who may not answer for the
  task (anyone but its owner) is replaced by the owner, with the notice
  `request addressed to <owner>: <to> cannot answer for this task`. The
  notice `asked <username>: <question>` is appended. Refused in this order,
  storing nothing: 400 `kind must be question, choice or confirm`,
  `question must be 1 to 2000 characters`, `choice needs 2 to 10 options`,
  `options must be distinct`, `options apply to choice`; 409 `task is
  archived`.
- **Answers.** The addressee answers with `POST
  /api/v1/requests/{id}/answer` `{answer}`, with a person's credential: the
  request is marked answered (audit `request.answer`) and `Answer to
  "<question>": <answer>` is sent to the task as a queued message by the
  answerer, waking it when asleep. Refused, changing nothing: 403 `only a
  person can answer` (the admin token), `this token is limited to task
  <n>` (a session token), `this request is addressed to <username>`; 404
  `request not found`; 409 `request already answered`, `request
  cancelled`; 400 `answer must be one of: <options>`, `answer must be yes
  or no`, `answer must be 1 to 10000 characters`.
- **Decisions.** Some choices are a person's, once, and no timer ever makes
  them. A package creates a decision of one of the kinds `plan` (approve,
  revise, abandon), `blocked` (revise, abandon, take_over),
  `review_disagreement` (side_with_reviewer, side_with_implementer,
  abandon, take_over), `approval` (approve, reject, abandon), `conflict`
  (retry, abandon, take_over), `policy` (adopt and recheck on Parley, recheck elsewhere), `main_red`
  (resume), `origin` (retry), `session_failed` and `session_limit` (retry,
  abandon, take_over), addressed to the task's owner, or to the member
  given for an approval or an item's decision. `GET
  /api/v1/decisions/{id}` shows it to its addressee and its task's owner
  (404 `decision not found` to anyone else). `POST
  /api/v1/decisions/{id}/answer` `{option, comment}` (PAT scope
  `decisions:answer`) records the answer once (audit `decision.answer`)
  and then runs the handler of its kind; refused, changing nothing: 403
  `only a person can answer`, `this token is limited to task <n>`,
  `insufficient permissions`, `this decision is addressed to <username>`;
  404 `decision not found`; 400 `option must be one of: <options>`,
  `comment must be at most 2000 characters`; 409 `decision already
  answered: <option> by <username>`, `decision cancelled`.
- **Archive** cancels a task's open requests and decisions.
- **Status.** Every task view carries the caller's `status`: `Finished`
  when archived, `Failed` when failed, `Needs you` when an open request or
  decision of the task is addressed to the caller, `Waiting on <username>`
  when the oldest open one is addressed to someone else, `Queued` when
  queued, `Working` when starting or working, else `Idle`.
- **The inbox.** `GET /api/v1/me/inbox` (a person's credential, PAT scope
  `tasks:read`) answers `{needs_you, waiting_on}`: the open requests and
  decisions addressed to the caller, and the open ones of the caller's
  tasks addressed to others, oldest first, none of an archived task, each `{type, id, task_number,
  item_ref, kind, text, options, to: {id, username}, created_at}`. Its
  section `done` lists the caller's finished items, oldest first, each
  `{id, item_number, change: {number, url} | null, commit, tokens,
  created_at}`; `DELETE /api/v1/me/done/{id}` removes an entry (404
  `entry not found` for another member's).
- **Notifications.** A request or a decision addressed to a member, an
  answer to a member's task by someone else, a workspace turning red or
  held (every member) and a check-in turn ending in an error (the owner)
  each notify: `request` `Task <n> asks you`, `decision` `Decision:
  <title>`, `answer` `<username> answered on task <n>`, `workspace_red`
  `Workspace <name> is red`, `workspace_held` `Workspace <name> is held`,
  `checkin_failed` `Check-in failed on task <n>`, and an item of theirs
  finishing (the owner) `item_done` `Item <n> is done`, its body `change
  <c>, commit <sha7>, <t> tokens` and its link `/items/<n>`. A rule that
  did not land notifies its author `rule_failed`, and the daily brief is
  the type `brief` (see Rules, the brief and issues). Each is an event
  `notification.<type>` `{id, type, title, body, link, browser}` on the
  member's own stream, `link` a path relative to the server's URL.
  `GET`/`PATCH /api/v1/me/notifications` (PAT scope `me:manage`) hold
  `{browser: {<type>: bool}, webhook: {url, types} | null}`: every type is
  on for the browser by default; a webhook set without `types` takes every
  type, a stored one keeps its types, `webhook: null` removes it. Checked in
  order: 400 `unknown notification type <type>` (browser, then webhook),
  `webhook url is required`, `webhook url must be http or https`. A new
  url answers its signing `secret` (64 hex characters) in that response
  only. Each notification of a type the webhook takes is POSTed as JSON
  `{id, type, title, body, link, created_at}` with `X-Outpost-Signature:
  sha256=<hex HMAC-SHA256 of the body keyed with the secret string>`; a 2xx
  within 10 s is delivered. A failed attempt is tried again 1, 3 and 6
  minutes after the one before, then logged as `notification <id> to <url>
  failed: <reason>` (`status <code>`, the connection error, `timed out
  after 10s`; `<url>` reads `(no webhook)` when the webhook was removed). The notify command gets each workspace_red, workspace_held
  and decision event once, `{event_id, type, title, body, link,
  created_at}` and a newline on standard input, killed after 30 s, retried
  the same way, then logged as `event <id> to command failed: <reason>`
  (`exit status <n>`, `timed out after 30s`). No change waits for a
  delivery.

## Events and MCP

- **The event stream.** `GET /api/v1/events` (team members) is a
  server-sent event stream of the changes the caller may see: its own
  tasks' `task.created` `{number, title, workspace}`, `task.state` `{from,
  to}`, `task.transcript` `{seq, kind, author, data}`, `task.message` `{id,
  state}` and `task.archived` `{number, from}`, and every workspace's
  `workspace.state` `{workspace_id, from, to, reason}`, and the caller's
  own `notification.<type>` events. A credential without the PAT scope
  `tasks:read` gets no task event and no notification. Each event is sent
  as `id`, `event` (its type) and one `data` line holding `{id, at, type,
  task_number | workspace_id, data}`. It starts after `Last-Event-ID`, else
  after `?after=<id>`, else with new events only, sending its start first
  as `id: <start>` with no data, so a client can resume from it;
  `?task=<n>` keeps one
  task's events (404 `task not found` for a task that is not the caller's).
  An idle stream sends `: keepalive` every 15 s. Events are kept 7 days: an
  older id answers 410 `event <id> is older than 7 days; reload`, an id
  not yet issued 400 `unknown event id <id>`. A client more than 1000
  events behind is disconnected and reconnects with its `Last-Event-ID`.
- **MCP.** `POST /api/v1/mcp` is an MCP server (Streamable HTTP, JSON-RPC
  2.0, protocol `2025-06-18`, no sessions) with the tools
  `list_workspaces`, `get_workspace`, `create_task`, `list_tasks`,
  `get_task`, `read_transcript`, `send_message`, `withdraw_message`,
  `archive_task`, `schedule_checkin`, `list_checkins`, `cancel_checkin`,
  `wait_for_ci`, `request_human`, `create_item`, `list_items`,
  `get_item` and `spawn_task`. A tool call is the API request it
  names, made with the caller's credential and its permissions; an API
  error comes back as a tool result with `isError: true` and the API's
  message. Requests and decisions are answered by people, never through
  MCP: no tool may name a decisions route or a route ending in `/answer`.
- **Session tokens.** Each session's start gives the agent a personal
  access token of the task's owner (`team:read`, `tasks:read`,
  `tasks:drive`, valid 24 h, renewed while the session runs) and
  configures its MCP client with `<session URL>/api/v1/mcp`: Claude Code
  through `--mcp-config` and a headers helper, Codex through
  `config.toml`. The token reaches only its task's routes, `GET
  /workspaces[/<ref>]`, `GET /events?task=<its task>` and `/mcp`; any other
  route answers 403 `this token is limited to task <n>`. Archive, a failed
  start and retry revoke it.

## Rules, the brief and issues

An answer can become a rule of the repository; each member can have a
daily brief; the team's numbers are one request away; and an item imported
from an issue keeps that issue told.

- **Record.** `POST /api/v1/decisions/{id}/answer` and `POST
  /api/v1/requests/{id}/answer` take `record: {form}`, `form` one of `adr`,
  `steering` and `decision` (400 `record form must be adr, steering or
  decision`; 400 `record does not apply to a rule decision`). After the
  answer, Outpost writes the rule in a one-shot container of the
  workspace's image: an ADR `docs/adr/<NNNN>-<slug>.md` (the next number
  that neither the default branch nor another open rule holds, `Status:
  accepted`, the decision's body or the request's question as its
  context, the answer as its decision), a line of `.specs/steering.md`, or
  `docs/decisions/<date>-<slug>.md` (`-2`, `-3` and on when that file is
  taken).
  It commits it as `Outpost <outpost@outpost.invalid>` with `docs: record
  <form> <slug>` on the branch `rule-<id>` (on Parley in the fork
  `<repo>--r<id>`), opens a change ready for review on Parley, GitHub and GitLab,
  and asks the answerer the decision `Record rule: <title>` (kind `rule`,
  options `approve`, `revise`, `discard`), whose body is the path and the
  text. The answer's response carries `rule` `{id, form, path, branch,
  change, state: "proposed", ...}`, or `null` when nothing was recorded. A
  step that fails stores no rule and leaves the notice `rule not written:
  <step> failed: <reason>` (`clone`, `fork`, `write`, `push`, `change
  opening`) on the task or item. `GET /api/v1/rules/{id}` answers a rule.
- **Approve, revise, discard.** Only the rule's author answers its
  decision (403 `only <username> can answer this rule decision`).
  `approve` lands it: on Git Outpost merges `rule-<id>` into the default
  branch and pushes it; on Parley, GitHub and GitLab it reports `outpost-gate`,
  `outpost-review` and `outpost-release` as passed (`rule approved by
  <username>`) and lands the change, then on Parley pushes the default
  branch to origin. The rule becomes `landed` with its commit. A landing
  that fails leaves it `approved` with the reason (`land failed: merge
  conflict`, `land failed: <hub's message>`, `push failed: ...`, `change
  <n> has no version for <sha7>`) and notifies the author `rule_failed`
  `Rule <n> did not land`; a failed push to origin after Parley's landing
  leaves it `landed` with `landed; push to origin failed: <reason>`.
  `revise` needs the new text as its comment (400 `revise needs the new
  text as its comment`): Outpost commits the revised text on the same
  branch and asks a new rule decision; a revise that fails leaves `rule
  <id> not revised: <reason>` and asks again with the text as it was.
  `discard` abandons the change and marks the rule `discarded`; a change
  the hub keeps open leaves `rule <id> discarded; change <n> not closed:
  <reason>`. A rule decision stays open when its task is archived, and
  stays in its author's inbox and brief. `POST /api/v1/rules/{id}/land`, by the
  author, lands an `approved` rule again or retries a pending push of a
  landed one (409 `rule is landed`, 409 `rule is not approved`).
- **The daily brief.** `PATCH /api/v1/me/brief` `{time, tz}` sets the
  local time (`HH:MM`, or `null` to turn it off) and the time zone (400
  `time must be HH:MM`, then 400 `unknown time zone <tz>`); a field left
  out keeps its value. `GET /api/v1/me/brief/settings` answers `{time,
  tz}`, off and `UTC` by default. Every minute the server sends each brief
  due, once per local day at the first tick at or after its time (a time a
  daylight-saving change skips comes the gap later, a repeated one at its
  first occurrence), as the notification `brief` `Your brief for <local
  date>`, linked to `/me/brief`. Its body: `Finished:`, a line per task of
  the member's that finished turns (`task <n>: 3 turns finished`) and per
  item moved to done, verifying (`landed`), planning by a revert
  (`reverted`) or abandoned, or `nothing`; `Needs you: <open asks
  addressed to them>`; `Spent: <tokens> tokens`, the tokens of the turns run on
  their accounts and of their items' sessions. `GET /api/v1/me/brief`
  answers the same over the 24 hours before now: `{from, to, text,
  finished: [{kind, number, what}], waiting: [{type, id, title}], spent:
  {input_tokens, output_tokens, by: [{kind, ref, tokens}]}}`.
- **Stats.** `GET /api/v1/stats?workspace=<name>&days=<n>` (members;
  `days` 1 to 90, default 7) answers `{from, to, days, tasks: {created,
  finished}, items: {created, done, abandoned, reverted}, landings, tokens:
  {input, output}, by_member: [{user: {id, username}, tokens: {input,
  output}}]}` over `[now - days x 24 h, now]`: tasks archived count as
  finished, landings count land attempts that landed, `by_member` lists the
  members with tokens, most first, then by username; turns on a team key
  count in `tokens` only. 400 `days must be 1 to 90`, 404 `workspace not
  found`.
- **Issues.** An item imported from an issue of Parley, GitHub or GitLab tells it:
  `Outpost item <n> plans this: change <c>` (without `: change <c>` for an
  item with no change) when its plan is approved (once per item), `Done in change <c>, commit <sha7>` when it is done, closing
  the issue, `Reverted: the health check failed on <sha7>` when its
  landing is reverted, and `Abandoned by <username>` (`Outpost` for its own)
  when it is abandoned. The updates are queued and sent every 30 seconds;
  a failure is tried again 2, 5 and 10 minutes after the first attempt,
  then leaves the notice `issue <n> not updated: <reason>` on the item. On
  GitHub the close is a comment then `state: closed`, on GitLab a note then
  `state_event: close`, and a failing close is retried without the
  comment. No item waits for its issue.

## The web UI

The server serves a browser UI under `/ui/`, built on the team's
[design system](https://github.com/agent-fox-dev/webui-design-system)
(React, Tailwind, Radix): `/` redirects to `/ui/`, and an invite's
`<external_url>/join/<token>` to `/ui/invite/<token>`. Every page and file
of the UI carries `Content-Security-Policy: default-src 'self'; connect-src
'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src
'self'; frame-ancestors 'none'`, `Cache-Control: no-cache` and an ETag, and
a 304 when the browser holds it already; a file the build does not have is
a 404 with the policy alone.

- **Sign-in.** `/ui/signin` offers each provider of `GET /auth/providers`
  and returns to `/ui/callback`, which trades the code for an API key
  (`POST /auth/callback`, 30 days) kept in the browser's `localStorage`.
  A 401 signs the person out and brings them back where they were after
  signing in again. `/ui/invite/<token>` accepts an invite.
- **Tasks.** `/ui/tasks` lists the member's tasks and, under Shared,
  those they have a role on. A task's page follows its transcript live
  over one `GET /api/v1/events` stream per page, which resumes with
  `Last-Event-ID` after a drop; a 410 reloads every view and says some
  updates were missed. Drivers send messages and notes, stop the task
  (after a confirmation) and take it over; the owner shares it. The diff
  page shows files and hunks, and a line's number opens a review comment
  on it. Previews opens each declared service with a port in a new tab,
  and Terminal a shell in the task's container.
- **Items.** `/ui/items` lists items with the API's filters (state,
  workspace, mine); an item's page shows its state, thread, versions with
  their gate and review, land attempts, and the viewer's open decisions.
- **Needs you.** `/ui/inbox` answers requests and decisions in place,
  with a comment and a record form where the API takes them, dismisses
  mentions and finished items, and lists what the member's tasks wait on.
- **Settings.** `/ui/settings` holds the member's agent accounts,
  secrets and brief time; Admins change a workspace's settings a field at
  a time, the team's roles and invites, and read the audit log.

A preview runs under `/p/<ticket>/` with `Content-Security-Policy: sandbox
allow-scripts allow-forms allow-popups`, whatever the service sends, so
that its page has an opaque origin and cannot read the UI's key.

The UI's source is `web/`; its build, `internal/web/dist`, is committed,
so building and testing the Go code needs no Node. `make ui` rebuilds it,
and `make ui-check` fails when the committed build is not the build of
`web/` as it stands. `web/design-system.lock.json` names the design
system's commit the copied files come from and the patches Outpost
applies to them.

## The command line

The CLI is apikit's, with Outpost's commands added. Give it the server and a
credential with `--endpoint-url` and `--api-key` (or `AK_ENDPOINT_URL` and
`AK_API_KEY`, or its configuration in `$AK_CONFIG_DIR`, default `~/.ak`).

```sh
outpost team show
outpost team invites create [--role member|admin] [--expires-days N]
outpost team invites list
outpost team invites revoke <id>
outpost invites accept <token>
outpost team members set-role <id> admin|member
outpost team members remove <id>
outpost team keys add --agent claude-code|codex --name <name> [--from-file <file>]
outpost team keys list
outpost team keys remove <id>
outpost team secrets set <NAME> [--from-file <file>] [--workspace <workspace>]...
outpost team secrets list
outpost team secrets delete <NAME>
outpost accounts add --agent claude-code|codex --kind subscription|api_key --name <name> [--from-file <file>]
outpost accounts list
outpost accounts remove <id>
outpost secrets set <NAME> [--from-file <file>]
outpost secrets list
outpost secrets delete <NAME>
outpost session-preview --agent claude-code|codex [--workspace <workspace>]
outpost audit [--action A] [--actor <user id>] [--since T] [--until T] [--before <id>] [--limit N]
outpost workspaces register <name> --hub parley|github|gitlab|git --repo <repo> --default-branch <branch> \
    --health <command> --image <image> [--hub-url <url>] [--health-timeout S] [--adopt-policy] \
    [--accept-weak-policy] [--protect GLOB=APPROVER]... [--protect-block GLOB]... [--credential-file <file>]
outpost workspaces list
outpost workspaces show <workspace>
outpost workspaces set <workspace> [--model ROLE=MODEL[@PROVIDER]]... [--health <command>] [--health-timeout S] [--image <image>] [--allowed-hosts <host,...>] [--paused|--resumed]
outpost workspaces recheck <workspace> [--health-timeout S]
outpost workspaces protect <workspace> <glob> --approver <member id> | --block
outpost workspaces unprotect <workspace> <glob>
outpost workspaces issues <workspace>
outpost tasks create --workspace <workspace> --agent claude-code|codex --model <model> [--base <branch>] [--title <title>] [--prompt <prompt>] [--mode auto|full] [--for <member>]
outpost tasks offer <n> <member>
outpost tasks reassign <n> <member>
outpost tasks list
outpost tasks show <n>
outpost tasks send <n> <text> [--steer]
outpost tasks withdraw <n> <message id>
outpost tasks retry <n>
outpost tasks setup <n>
outpost tasks archive <n>
outpost tasks transcript <n> [--after <seq>] [--limit N]
outpost tasks set <n> [--idle-timeout 5|10|15|30] [--mode auto|full]
outpost tasks checkins <n>
outpost tasks checkin <n> (--in <minutes> | --at <time>) [--every <minutes>] [--until <time>] --note <note>
outpost tasks uncheckin <n> <id>
outpost tasks wait-ci <n> <ref>
outpost tasks services <n>
outpost tasks preview <n> <port>
outpost tasks terminal <n>
outpost tasks list --shared
outpost tasks share <n> --general private|team_watch|team_drive
outpost tasks grant <n> <member> --role watcher|driver
outpost tasks ungrant <n> <member>
outpost tasks note <n> <text>
outpost tasks diff <n>
outpost tasks comment <n> <path>:<line> <text>
outpost tasks thread <n>
outpost tasks stop <n>
outpost tasks takeover <n> [--stop]
outpost tasks resume <n>
outpost tasks promote <n> --kind feature|defect|change --title <title> [--no-plan] [--no-plan-approval]
outpost items create <workspace> --kind feature|defect|change (--title <title> --text-file <file> | --issue <n> | --package <NN>) [--no-plan] [--no-plan-approval] [--for <member>]
outpost items import <workspace> <issue> --kind feature|defect|change [--no-plan] [--no-plan-approval]
outpost items list [--state <state>] [--workspace <workspace>] [--mine]
outpost items show <n>
outpost items plan <n>
outpost items pause <n>
outpost items resume <n>
outpost items abandon <n>
outpost items give-back <n>
outpost items implement <n>
outpost items land <n>
outpost items versions <n>
outpost items takeover <n>
outpost items reassign <n> <member>
outpost items offer <n> <member>
outpost offers withdraw <id>
outpost items note <n> <text>
outpost items thread <n>
outpost events [--after <id>] [--task <n>]
outpost inbox
outpost answer <id> <answer> [--record adr|steering|decision]
outpost decide <id> <option> [--comment <comment>] [--record adr|steering|decision]
outpost rules land <id>
outpost brief
outpost brief set [--time HH:MM] [--tz <zone>] [--off]
outpost stats [workspace] [--days <n>]
outpost decisions show <id>
outpost notifications show
outpost notifications set [--webhook <url>] [--types a,b] [--no-webhook] [--browser-on a,b] [--browser-off a,b]
```

`decide` and `answer` with `--record` add the line `rule <id>: <path>`;
`rules land` prints `rule <id> <state>`. `brief` prints the brief's text
and `brief set` `brief at <time> <zone>` or `brief off (<zone>)`. `stats`
prints `tasks created`, `tasks finished`, `items created`, `items done`,
`items abandoned`, `items reverted`, `landings`, `tokens: <input> in,
<output> out` and a `<username>: <tokens> tokens` line per member.
`inbox` prints `<id> <type> task <n>: <text>` (`item <n>` for an item's)
per request or decision under `Needs you` and `Waiting on`, a waited-on
line ending `(waiting on <username>)`. The `items` commands and `tasks
promote` print each item as `<n> <state> <title>`, a held one ending
`(<hold>)`; `items note` prints `Noted on item <n>: <id> (<state>)` and
`items thread` one entry a line. `items implement` and `items land`
print `item <n> <state>`, `items versions` one line per version, `<version> <sha7> gate
<gate> review <review>`, and `items takeover` the `git push <remote>
HEAD:<branch>` that sends work to the item's branch. `items create` takes exactly one of
`--text-file`, `--issue` and `--package`, else it exits 2 before sending
anything; `--text-file` sends the file's content as the item's text. `notifications set` sends its flags in one request: `--types`
alone changes the stored webhook's types. `notifications show` and `set`
print `<type> browser on|off` per type, then `webhook <url> <types>` or
`webhook none`, and a new webhook's secret once.

`tasks offer` and `items offer` print `offer <id> sent to <member>`,
`offers withdraw` `offer <id> withdrawn`, and `tasks reassign` `task <n>
is owned by <member>`.

`tasks takeover` prints the `git push <remote> HEAD:<branch>` that sends
work to the held task's branch; with `--stop` it stops a running turn
first, going on when none is running. `tasks thread` prints one line per
entry, `<time> <username> <type>: <text>`, and `tasks diff` the patch.
`tasks comment` takes the file and line as `<path>:<line>`, split at the
last colon; anything else exits 2 before any request.

`tasks preview` prints the preview's full URL. `tasks terminal` needs a
terminal on standard input: it puts it in raw mode, sends its size at the
start and on every change, and exits 0 when the shell exits.

`events` prints each event as one JSON line, `{id, at, type, task_number |
workspace_id, data}`, until interrupted (exit 0). When the server ends the
stream it reconnects after 1 s from the last event printed (or where the
stream started, before any); a refused
stream prints the API's error and exits 1. It trusts the CA file of
`--ca-file` or `AK_CA_FILE`.

`tasks create` reads the prompt from `--prompt`, else from standard input
with one trailing line break removed; an empty prompt exits 2 before any
request.

A workspace is named by its id or its name. `workspaces register` reads
the hub's credential from standard input or `--credential-file`, never from
an argument: for Parley, GitHub and GitLab an empty credential exits 2 (`no
credential on stdin`) before any request; for plain Git standard input is
read only when it is not a terminal, and an empty credential sends none.
`register` and `recheck` wait for the health command, up to its timeout
(default 600 s; `--health-timeout`) plus 120 seconds.

A credential or secret value is never an argument: `add` and `set` read it
from standard input, or from `--from-file`, with one trailing line break
removed. An empty value exits 2 (`no value on stdin`, `<file>: empty file`)
and a value given as an argument exits 2 with cobra's argument-count
message, both before any request.

apikit's `login`, `user`, `keys` and `tokens` commands are there too. Each
command prints a plain-text summary, or with `--json` the answer's body
(nothing for an answer without one). It exits 0 on success, 1 when the API
answers an error (printing the API's error envelope), and 2 when the server
cannot be reached or the command is wrong.

## Tests

```sh
make test        # go test ./... -count=1, then the UI's vitest checks
make lint        # go vet -tags gitlab_live, tsc, eslint and prettier --check, then make ui-check
go test ./... -count=1
go vet ./...
go test -tags podman ./internal/engine/... ./internal/tasks/... ./test/compose/... -count=1   # needs Podman (CONTAINER_HOST naming its socket) and podman-compose
```

The task tests run a fake agent that speaks Claude Code's and Codex's
output (`internal/agent/agenttest`) on an in-process engine; the tests of
the tag `podman` run a task on Podman itself, which must be able to give a
container `userns auto`. A rootful Podman (such as a Podman machine) needs a
subordinate id range for the user `containers` in `/etc/subuid` and
`/etc/subgid`, for example `containers:2147483647:2147483648`, and that
user to exist.

The browser tests (`internal/web`, and `TestE2E_WebTask` and
`TestE2E_WebDecision` in `cmd/outpost`) drive headless Chrome or Chromium
through `internal/web/webtest` and skip without one; `CHROME_PATH` names
it where it is not found. `make test` and `make lint` install the UI's
packages with `npm ci` when `web/node_modules` is missing.

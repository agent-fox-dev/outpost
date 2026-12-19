# Run, share and land coding-agent work on self-hosted workspaces

## Intent

Outpost lets a team hand software work to coding agents and get back changes
it can trust, on infrastructure it controls. Agents run in isolated
workspaces that cost nothing while idle; people watch, steer and take over
that work together; routine work goes from a request to a change landed on a
healthy main branch without a person, never over a rule a person set and
never deciding for a person. Everything Outpost does is reachable through
its REST API and, for agents, through MCP, so any interface is built on the
same surface.

## Goals

- A member starts an agent task through the API, the CLI, an MCP call or
  the web UI, and its first agent output appears within 30 s when the
  workspace image is cached and the container is warm, within 3 min cold.
- A session with an idle agent and no client activity stops its container
  after 5 minutes (configurable), keeps its files, branch and transcript, and
  wakes on the next trigger with first output within 10 s.
- A work item goes from `new` to `done` (landed on the default branch,
  health command passing, pushed to origin where the hub needs it) with no
  person involved beyond the `plan` decision, wherever the landing policy
  allows it.
- No change lands while the workspace's landing policy is not met, and no
  typed decision is answered by anything but a person.
- Each member's "needs you" list holds exactly the requests and decisions
  addressed to them, and each is answerable in one call or one action.
- A Watcher sees a task's transcript, diff, previews and status; a Driver
  can also send messages and notes, answer requests, stop the agent and take
  over; access revoked takes effect within 1 minute.
- Every operation the web UI or CLI performs is a documented endpoint of
  the versioned REST API.
- A workspace on Parley, GitHub, GitLab or plain Git can be registered, and
  each shows the landing guarantee its hub gives.

## Non-goals

- Phone support (mobile layouts, push to phones, native apps) and a desktop
  app. A later PRD.
- Slack, voice, whiteboards, remote desktop, public preview links.
- Multi-tenant hosting, billing, more than one team per install, custom
  roles, SCIM.
- An admin taking over a running task; admins reassign idle work only.
- Board channels, playbooks, bots with their own triggers.
- Building, forking or editing spec: Outpost uses spec's commands as they
  are, and never writes package files itself.
- Re-implementing in Outpost what a Parley hub provides (forks, change
  versions, policy evaluation).
- Migrating nightshift's installations or data. nightshift is discontinued;
  its behaviour is the reference for the autonomous lane, nothing more.
- Webhook watches, egress secret injection, short-lived cloud credentials,
  shared workspaces for several tasks, VM backends: later PRDs.

## Background

`agent-fox-dev/outpost` is empty apart from its licence: every command,
endpoint and term below is new.

Outpost takes its product shape from three sources:

- **Polaris** (plrs.sh), a hosted service that runs coding agents on cloud
  machines that sleep when idle, with an inbox of what needs a person,
  session sharing, check-ins, previews and diff review. It is SaaS-only,
  GitHub-only and has no autonomous landing.
- **nightshift** (`agent-fox-dev/nightshift`), a Go daemon that drives work
  items on a Parley hub: planning with `af-spec`, implementation with
  `af-impl`, a gate run by `speca`, a fresh-context review reported as a
  check, landing under the hub's policy, verification by a health command,
  repair and revert, an inbox of typed decisions, notes, take-over, rules
  written back to the repository, a daily brief and issue comments. It
  serves one person and requires Parley. Outpost replaces it; its
  `docs/architecture.md`, specs `01`–`10` and ADRs `01`–`12` describe the
  behaviour the autonomous lane keeps.
- **spec** (`agent-fox-dev/spec`), the contract format and its commands:
  `spec` writes a package from a PRD, `specr` renders a task, `speca` claims
  tasks, records evidence, closes tasks on evidence and runs the gate,
  `specp` reads PRD documents; the skills `af-prd`, `af-spec` and `af-impl`
  run inside agent sessions, with a controller mode for unattended use.

The API server is built on `txsvc/apikit` (latest release v0.6.0), which
provides sign-in, users, organizations, API keys, personal access tokens
with `resource:action` scopes, the JSON error envelope, health probes,
configuration and an embeddable CLI.

## Requirements

Unless an area says otherwise: every endpoint answers errors in apikit's
envelope `{"error": {"code": N, "message": "..."}}`; an unauthenticated call
gets `401`, a call without the scope or access it needs `403`, an unknown
id `404`, a request that breaks a field's rules `400` naming the field, and
a request that conflicts with the current state `409` naming that state.
A refused call changes nothing. The CLI prints the same message and exits
non-zero.

Constraint: Go, built on `txsvc/apikit` at its latest release; the store is
apikit's SQLite. Constraint: the server runs on Linux with a Docker engine;
the CLI runs on Linux and macOS, Windows is best effort. Constraint: one
`docker compose up` starts a complete install.

### Server, team and sign-in

The operator starts Outpost; on first start it creates the team as one
apikit organization and prints the bootstrap admin token once. Members sign
in through the OAuth providers the configuration names (GitHub, Google or
any OpenID Connect provider) or accept an invite link. Team roles are Admin
and Member. Admins invite and remove members, add team API keys for agents,
add team secrets, and read the audit log.

Members connect agent accounts: a personal subscription or API key for
Claude Code or Codex. Admins add team API keys usable by every member.
Subscriptions are never usable by anyone but their owner. A saved key is
never shown again.

Secrets exist per member and per team. A session receives its owner's
personal secrets and the team secrets for its workspace, and nothing else.

Outpost registers its own scopes for personal access tokens, at least
`tasks:read`, `tasks:drive`, `items:read`, `items:write`,
`decisions:answer`, `workspaces:admin`, `team:admin`.

Failures: a sign-in through a provider not in the configuration answers
`404`; an expired or revoked invite answers `410`; removing the last Admin
answers `409`; starting the server with a configuration apikit refuses exits
non-zero with apikit's message and serves nothing.

### Workspaces and hubs

An Admin registers a workspace: a repository on a hub, its hub kind
(`parley`, `github`, `gitlab`, `git`), its default branch and its health
command. Registration runs checks in a fixed order and stops at the first
failure, storing nothing and answering `400` with the check's name and
reason: the repository is reachable with the given credential; the default
branch follows origin; the health command passes on the default branch
within its timeout (default 10 minutes); the landing policy requires
Outpost's three checks `outpost-gate`, `outpost-review`, `outpost-release`.
On Parley, `--adopt-policy` writes those checks into the hub's policy; on
GitHub and GitLab, Outpost lists what branch protection must require; on
plain Git, the policy is Outpost's own.

On GitHub and GitLab, when branch protection does not require the three
checks, the workspace registers for tasks only; work items in it answer
`409` "branch protection does not require Outpost's checks" unless an Admin
registered it with `--accept-weak-policy`, which is recorded in the audit
log and shown on the workspace.

Each workspace shows its guarantee: on Parley "nobody can bypass the
policy", on GitHub/GitLab "people with admin rights can bypass it", on
plain Git "anyone with push rights can bypass it".

An Admin marks sensitive paths with `protect <glob>`: a change touching them
waits for an approval by the named person, or with `--block` never lands.
`unprotect` removes only rules Outpost wrote and answers `404` for any
other. A registration with no protected path succeeds and returns one
warning line saying every change lands without a person.

A workspace has a state, `green`, `red` or `held`, stored, shown and kept
across restarts. A capability the hub kind lacks (issues on plain Git) is
reported as unavailable with its reason; a call that needs it answers `409`
naming the capability.

When the hub is unreachable, Outpost keeps serving; calls that need the hub
answer `503` naming it; work waiting on the hub resumes when it answers
again, without repeating a step that already happened.

### Tasks and their workspaces

A member creates a task: workspace, base branch (default: the default
branch), agent (`claude-code` or `codex`), model, prompt, optional title
(default: the prompt's first non-blank line). Outpost starts a container
from the workspace image with a persistent volume, checks out a task branch
(`outpost/<task-number>`; on Parley a task fork), runs `.agents/setup` on a
new volume and `.agents/resume` on every start and wake, then starts the
agent with the prompt. `.agents/resume` is the only script that receives
secrets. A failed script is shown with its last 200 lines and does not stop
the task; Outpost never reruns setup by itself.

The agent keeps running with no client connected. The transcript is stored
and streamed. A message sent while the agent is busy is queued for its next
turn; a Driver can choose steer to deliver it during the current turn.

Each workspace sets a model, and optionally a provider, for three roles:
planner, implementer, reviewer.

Every task and item has a permission mode, set by its owner: `auto` or
`full`. Tasks default to `auto`, items to `full`. In `full` every command and
edit runs. In `auto` edits and commands run, except three risky actions: a
push to any branch but the session's own, a network request to a host the
workspace does not allow, and a write outside the repository's working
tree. A risky action first goes to an AI reviewer with a fresh context,
which allows or refuses it within 60 s; an allowed action runs; a refused
one, or one the reviewer does not answer in time, becomes a request to the
owner and Drivers, and the action waits until a person allows or refuses
it. Each risky action, the reviewer's verdict and any person's answer are
recorded in the transcript. Changing the mode applies from the next turn.

A container stops when the agent is idle and no client has acted on the
task for 15 minutes and the idle timeout (default 5, allowed 5, 10, 15, 30
minutes) has passed. Files, uncommitted changes, branch and transcript
persist; background programs stop and the services in `.agents/services.yaml`
restart on wake. A container wakes on: a message or note, opening a preview
or the terminal, a due check-in, a CI or gate result, an item step.

Archiving a task stops its container, cancels its check-ins, and keeps its
volume 30 days; after that the volume is deleted and the task stays readable
without its files.

Failures: no agent account and no team key for the chosen agent answers
`409` "connect an account for <agent>"; the image cannot be pulled or the
container cannot start, the task goes `Failed` with the engine's message
and a retry action; more containers awake than the configured limit
(default 40), the task waits as `Queued` and starts when one stops.

Constraint: one container per session; a session can read neither another
session's volume nor its secrets, even with the same owner; containers run
rootless, without the host's Docker socket, with CPU and memory limits.

### Waiting: check-ins and CI

An agent schedules a check-in through MCP: once, up to 7 days ahead, or
repeating at intervals of at least 5 minutes for up to 7 days. When it is
due, Outpost wakes the container and resumes the agent with the full
conversation. A routine check-in notifies nobody; one that fails or needs
input does. Archiving a task cancels its check-ins; stopping the agent does
not.

An agent calls `wait_for_ci(ref)`; the container may sleep; the CI result
from the hub wakes it with that result, or after 60 minutes a timeout notice
does. A newer push replaces the wait for the older commit.

Failures: a check-in more than 7 days ahead or repeating more often than
every 5 minutes is refused with the limit in the message; a hub that never
reports CI produces the timeout notice at 60 minutes.

### Requests, decisions and notifications

Every task and item shows one status: `Working`, `Needs you`, `Waiting on
<name>`, `Queued`, `Failed`, `Finished`, `Verified`, `Idle`. `Verified`
means finished, every spec task closed on evidence, and the health command
passing on the branch.

An interactive agent asks a person through `request_human(kind, question,
options, to)`; `to` defaults to the owner. A `to` naming someone who is not
a member, or who cannot drive the task, leaves the question in the
transcript, addressed to the owner, with a notice saying why.

The item engine asks through typed decisions, each with fixed options:
`plan` (approve, revise, abandon), `blocked` (revise, abandon),
`review_disagreement` (side_with_reviewer, side_with_implementer, abandon),
`approval` (approve, reject, abandon), `conflict` (retry, abandon),
`policy` (adopt, recheck), `main_red` (resume), `origin` (retry),
`session_failed` and `session_limit` (retry, abandon). Five kinds also offer
`take_over`. `approval` goes to the person the sensitive-path rule names;
the others go to the item owner. A decision waits until a person answers
it; no timeout picks an option. A decision can only be answered with a
person's credential; an agent token or API key answers `403`. Answering a
decision already answered answers `409` with the answer given.

Each member's "needs you" list holds both kinds addressed to them, oldest
first, plus unread threads and a "waiting on <name>" view of what they
asked others.

Notifications: browser notifications in the web UI per type, outbound
webhooks per member to a URL they set, and a server-side notify command
run for `workspace_red`, `workspace_held` and each new decision. A webhook
or command that fails is retried 3 times over 10 minutes and then logged;
it never blocks the work.

### Sharing, driving, notes and take-over

A task is private by default; a work item is visible to the team by
default. The owner sets general access (`private`, `team_watch`,
`team_drive`) and per-person Watcher or Driver grants. Only the owner
changes access, model and agent; a Driver trying answers `403`.

Watchers see transcript, diff, previews, status and thread. Drivers can
also send messages and notes, answer requests and decisions, stop the
agent, comment on the diff, open the terminal and take over.

A Driver's turn runs on the Driver's own agent account, else a team key;
with neither, the call answers `409` "connect an account". The owner's Git
credentials and personal secrets stay in use. Each turn records who started
it and which account it ran on. Removing someone's drive access cancels
their queued messages; a turn already running finishes.

A note never interrupts a running session: it reaches the next session as a
finding that session must follow. On an item every state before landing has
a next session, so a note is never too late until the item lands.

Take over ends the current session, holds the task or item, and returns the
branch to push to. Resume gives it back; on an item, a version the person
pushed is gated and reviewed as an agent's is. Taking over an item that has
landed answers `409`.

@mentioning a member in a transcript adds the task or item to their list and
notifies them; if they lack access, the owner is asked to grant it.

### Work items and planning

A work item has a number, a kind (`feature`, `defect`, `change`), a state,
an owner and a thread. It is created from typed text, an issue imported
from the hub, an active spec package already on the default branch (goes
straight to `ready`), or by promoting an interactive task, whose
conversation becomes the item's text.

States: `new`, `planning`, `ready`, `implementing`, `reviewing`, `landing`,
`verifying`, `publishing`, `done`, `abandoned`; `paused` and `taken_over`
hold an item in any state before `done`. An item's next step is decided from
the hub and the store, never from what a session reports.

Planning: a planner session runs `af-spec` in controller mode on the item's
task branch under a package number Outpost reserves; a reviewer with a fresh
context reads the package against the item's text, up to 3 rounds. The
`plan` decision shows the package, its draft change, the files it expects to
touch and the policy rules those files select. `approve` activates the
package and the item is `ready`; `revise` sends it back with the comment;
`abandon` ends it. With `--no-plan-approval` the item goes on without a
decision when the reviewer agrees; a reviewer still objecting after 3 rounds
always asks. Work too large for one package is split: the remaining parts
become new items, owned by the same person, waiting until someone plans
them.

Failures: the workspace has no spec root, creating an item answers `409`
"initialise spec first"; the installed spec version is outside the
supported range, the autonomous lane refuses to start any session and
reports the found and supported versions; a planner session that ends
without a package raises `session_failed`.

Constraint: the autonomous lane accepts spec versions `>= 1.6.3` and
`< 2.0`, read from the commands' reported version at start and before each
session.

### Implementation, gate and review

A `ready` item starts once every package it depends on is finished on the
default branch. The implementer runs `af-impl --no-merge` task by task and
pushes. Outpost counts the work only when the hub shows a new version and
spec shows no open task.

On every version Outpost runs the gate (`speca`) and reports `outpost-gate`;
a reviewer with a fresh context reviews every gated version and reports
`outpost-review`. Findings start a rework (`af-impl --rework`) until both
pass; then the item is `landing`. A review is a check, never an approval.

Outpost asks only on a version touching a blocked path (`blocked`) or a
reviewer objecting 3 times in a row (`review_disagreement`).

At most one implementer session is active per item; a second start answers
`409`.

### Landing, verifying and publishing

A `landing` item lands when neither it nor its workspace is paused, the
workspace is `green`, the policy still requires the three checks, and a sync
from origin leaves the default branch up to date, ahead, or fast-forwarded to
a tip the health command passed on. Outpost reports `outpost-release` and
asks the hub to land exactly that version. Outpost never lands over the
policy.

Outpost asks: `approval` for a change on a protected path; `conflict` after
2 conflicts in a row; `policy` when the policy no longer requires the checks,
which holds the workspace until answered.

After landing the health command runs on the landed commit. When it passes,
the default branch is pushed to origin where the hub needs it and the item
is `done`, with an unread entry naming the change, the commit and the tokens
spent. When it fails, the workspace is `red`, nothing else lands or is
pushed, and one repair `defect` item runs ahead of all others. When the
repair does not make the branch healthy, Outpost reverts the landing, and
the item returns with its `plan` decision and the health command's output.
`main_red` (resume) covers a branch the revert did not heal; `origin`
(retry) covers a refused push, a diverged origin, or a sync failing 3 times.

End-to-end: an Admin imports an issue as an item; the planner writes a
package; the owner approves `plan` through the API; the implementer
implements and pushes; gate and review pass; the item lands on the hub; the
health command passes; the branch is pushed to origin; the item is `done`
and the issue is commented on and closed.

### Delegation

Hand over: the owner offers a task or item to a member, who accepts or
declines. On accept, ownership, agent account, Git credentials and personal
secrets switch on the next session; the previous owner keeps Driver access;
open child items and tasks are offered with it.

Assign at creation: a task or item created for another member waits, not
started, until they accept.

An Admin reassigns idle work whose owner has left the team; reassigning
running work answers `409`.

`spawn_task(brief, workspace, agent, model)` from an interactive agent:
the agent must have pushed a starting commit. In a workspace with a spec
root it creates a work item from the brief based on that commit; otherwise
an interactive task on a new branch from it. The child is owned by the
parent's owner at spawn time, has permissions no higher than the parent's,
cannot spawn, and its first result goes back to the parent once. A team
may spawn at most 50 children a day (configurable); the next answers `429`
with the reset time. A spawn without a pushed commit answers `409`.

The audit log records access changes, hand-overs, reassignments, take-overs,
spawns, claims, decision answers with who answered, secret creation and
use, and team account use; it is kept 1 year.

### Rules, brief and issues

An answer given with `record` is written into the repository as a rule (an
ADR, a steering line or a file under `docs/decisions/`) through a change
that lands only after its author approves the text.

A daily brief per member at the time they set: what finished, what waits
for them, what was spent. `outpost brief` and `outpost stats [<workspace>]
[--days N]` give the same on demand.

An item imported from an issue comments on that issue when its plan is
approved, when it is done (and closes it), and when it is reverted or
abandoned. On plain Git the import answers `409` "no issues on this hub".

### API, MCP, CLI and web UI

Every capability is an endpoint under `/v1`, described in an OpenAPI 3.1
document served by the server and tested against it. A breaking change
requires `/v2`. A resumable event stream delivers every state change, request
and decision; a client reconnecting with the last event id it saw receives
every event after it, or `410` when that event is older than 7 days.

Outpost's MCP server offers the same operations to agents, inside sessions
and outside Outpost, authenticated with the caller's token and limited by its
scopes; answering decisions is never among them.

The `outpost` CLI covers every endpoint, prints JSON with `--json`, and
exits `0` on success and non-zero with the API's message on failure.

The web UI targets desktop browsers and uses only the public REST API and
event stream: task and item views with the live transcript, the "needs you"
list, the diff with line comments (sent to the agent as findings), previews
of the ports in `.agents/services.yaml` behind sign-in, the terminal,
workspace, team and audit settings.

Limits: 25 members, 40 awake containers, 10 viewers per transcript, 200 open
items per workspace on the reference host (8 CPU, 32 GB).

Each session's MCP server authenticates with a personal access token of the
session owner, scoped to that session's task or item, expiring after 1 day
and revoked when the session ends. A session running longer than 1 day gets
a new token before the old one expires. A call with a revoked or expired
token answers `401`.

## Design Decisions

1. Two lanes, interactive and autonomous, share one runtime, inbox and
   sharing model; a task can be promoted to an item and an item taken over.
2. Parley is the preferred hub and the default when configured; it is not
   required. The landing guarantee per hub kind is shown, not hidden.
3. spec is required for work items and optional for tasks; Outpost calls
   only its commands and published schemas.
4. A Driver's turn runs on the Driver's own agent account; the owner's Git
   credentials and secrets stay.
5. A spawned child belongs to the parent's owner at spawn time.
6. REST API and MCP first; the web UI is one client of the public API.
7. One container per session; no shared workspaces in this PRD.
8. Check names are `outpost-gate`, `outpost-review`, `outpost-release`.
9. On GitHub and GitLab, work items need branch protection that requires
   Outpost's checks, or an Admin's explicit `--accept-weak-policy`.
10. One PRD for the whole MVP; `spec` splits it, the server, team and
    sign-in area first.
11. Session tokens are 1-day PATs revoked at session end, because apikit
    has no shorter expiry; a shorter expiry is a later request to apikit.
12. Outpost has its own permission modes, `auto` (risky actions checked by
    an AI reviewer, then a person) and `full`; tasks default to `auto`,
    items to `full`, because item sessions run unattended and are guarded
    by the container, the gate and the review.
13. spec versions `>= 1.6.3, < 2.0` are accepted, so minor releases need no
    Outpost change and a major one does.

## Dependencies

- `txsvc/apikit`, latest release (v0.6.0 at the time of writing): the API
  server, sign-in, organizations, tokens, error envelope, CLI base.
- `agent-fox-dev/spec`: `spec`, `specr`, `speca`, `specp` and the skills
  `af-prd`, `af-spec`, `af-impl`, in controller mode.
- A Parley hub's REST API, as nightshift uses it (workspaces, forks,
  changes and versions, checks, policy and its evaluation, approvals, land,
  revert, push, issues).
- GitHub REST API; GitLab REST API (later in the split).
- Docker Engine API.
- The Claude Code and Codex CLIs, run headless.
- `agent-fox-dev/nightshift`: reference behaviour only; discontinued.

## Verified External API

`txsvc/apikit` v0.6.0, read in its source (`apikit.go`, `server.go`,
`cli.go`, `sdk.go`, `internal/handlers/pat.go`):

- `func LoadConfig() (*Config, error)`
- `func NewServer(cfg *Config, checker HealthChecker) *Server`
- `func (s *Server) APIGroup() *echo.Group`
- `func (s *Server) MountHandlers(database *DB, permissions ...Permission) error`
- `func (s *Server) Start() error`, `func (s *Server) Shutdown(ctx context.Context) error`
- `func OpenDatabase(path string) (*DB, error)`
- `func Bootstrap(ctx context.Context, database *DB, opts BootstrapOptions) error`
- `type Permission struct { Resource string; Action string }`
- `func RequirePermission(c echo.Context, resourceType, action string) error`
- `func RequireAdmin(c echo.Context) error`, `func RequireOwnerOrAdmin(c echo.Context, resourceOwnerID string) error`
- `func GetUserID(c echo.Context) string`, `func GetAuthInfo(c echo.Context) *AuthInfo`
- `func WriteAPIError(c echo.Context, code int, message string) error`
- `func (s *Server) OnAfterUserCreate(fn AfterUserCreateFunc)` and the
  `OnBeforeOrgDelete`, `OnAfterOrgDelete`, `OnBeforeUserDelete`,
  `OnAfterUserDelete` hooks
- `func RootCommand() *cobra.Command`, `func CLIClientFromCmd(cmd *cobra.Command) (*CLIClient, error)`,
  `func CLIPrintResult(cmd *cobra.Command, v any) error`, `func CLIHandleError(cmd *cobra.Command, err error) error`
- `func NewClient(baseURL string, opts ...ClientOption) *Client`
- PAT expiry: the create request's `expires` is a whole number of days.
  **NOT FOUND**: an expiry shorter than one day.
- **NOT FOUND**: an event-stream (SSE) helper; Outpost serves its stream on
  apikit's Echo group itself.

**unverified**: spec's commands and envelopes (read from its README; not
installed here), Parley's REST API (read from nightshift's fake hub), the
GitHub, GitLab and Docker Engine APIs, the Claude Code and Codex headless
interfaces.

## Glossary

- **task**: an interactive agent session on a branch, moved turn by turn by
  people.
- **work item**: a unit of autonomous work with a number, kind, state and
  thread, moved by Outpost from `new` to `done`.
- **session**: one run of an agent in its own container, for a task or for
  one step of an item (planner, implementer, reviewer).
- **workspace**: a repository on a hub registered with Outpost, with its
  default branch, health command, policy and state.
- **hub**: the system holding the repository and its changes: Parley,
  GitHub, GitLab or plain Git.
- **typed decision**: a question from the item engine with a kind and fixed
  options, answered only by a person.
- **note**: a message that never interrupts and reaches the next session as
  a finding it must follow.
- **finding**: an instruction a session must act on, from a reviewer, a
  person or a diff comment.
- **gate**: `speca` run on a version, reported as `outpost-gate`.
- **Driver / Watcher**: per-task access to steer, or only to see.
- **take over**: a person holds a task or item and pushes to its branch
  themselves.

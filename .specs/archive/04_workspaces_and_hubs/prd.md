---
spec_id: "04"
spec_name: "workspaces_and_hubs"
title: "Register workspaces on their hubs and show what each guarantees"
status: "archived"
created_at: "2026-12-19T17:03:50Z"
intent_hash: "780966f849bce64a43742b044012572119796ad078456165c29e392a9250fe3b"
contract_hash:
  requirements.json: "62360e693adc849f84c2be05db7ccc4adcb11c82b9e465f0f9a19c0b50b2a8cb"
  tasks.json: "6524d7b8215699399effcb1696922310ecafbcbf387add51ee002e13c962f66f"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---

# Register workspaces on their hubs and show what each guarantees

## Intent

Every piece of agent work happens in a repository the team already keeps on
a hub, and the team must know before any work starts whether that
repository is reachable, healthy and guarded by a landing policy, and how
strong that guard is. This package lets an Admin register a repository on a
Parley, GitHub or plain Git hub as a workspace only after it passes the same
checks in the same order, shows each workspace's landing guarantee, its
state and what its hub can and cannot do, lets an Admin protect sensitive
paths, and keeps Outpost serving when a hub or the container engine is
away.

## Goals

- An Admin registers a workspace in one call; it is stored only when the
  repository is reachable with the given credential, its default branch
  follows origin, its health command passes on the default branch in a
  container within its timeout, and its landing policy requires Outpost's
  three checks (or, on GitHub, the Admin accepts a weaker policy).
- Every workspace shows its hub's guarantee, its state (`green`, `red`,
  `held`), whether it accepts work items, and which hub capabilities are
  unavailable and why.
- An Admin protects a path pattern so that changes touching it wait for a
  named member's approval or never land, and removes only the rules Outpost
  wrote.
- A hub or container engine that does not answer turns only the calls that
  need it into `503`; everything else keeps answering.
- A team secret can be limited to some workspaces.

## Non-goals

- GitLab: `17 gitlab_hub`. Registering a workspace with the hub `gitlab`
  answers `400` until then.
- Enforcing protected paths at landing, the `approval` and `policy`
  decisions, and moving a workspace to `red` or `held` from the item engine:
  `08`, `13`. This package stores the rules and the state, sets the state
  from its own recheck, and offers the checks.
- Tasks, sessions and their containers: `05 task_sessions`. This package
  runs only the one-shot containers of the health check.
- Removing a workspace, moving it to another hub, renaming it.
- Hub webhooks: hubs are asked, not listened to.
- The web UI's workspace settings: `16 web_ui`.

## Background

Packages `02_server_team_and_sign_in` (implemented) and
`03_agent_accounts_secrets_and_audit` (specified, implemented before this
one) give the server (`internal/server/server.go`, mounted at `/api/v1`),
the team and its membership and Admin checks (`internal/team`), the PAT
scope `workspaces:admin` (`internal/server/scopes.go`), the OpenAPI document
(`api/openapi.yaml`), the CLI (`internal/cli`), encryption of saved
credentials with `internal/vault`, team secrets and `secrets.ForSession`
(`internal/secrets`), the session preview (`internal/accounts/preview.go`)
and the audit log with `audit.Record` (`internal/audit`).

Nothing knows a hub, a workspace or a container engine yet. The install runs
on Podman (`Containerfile`, `compose.yaml`).

Parley's REST API, as nightshift uses it (`agent-fox-dev/nightshift`,
`internal/hub`, `internal/policy`; `agent-fox-dev/parley`, `docs/api.md`):
every call carries `Authorization: Bearer <token>`; a workspace is
`GET /api/v1/workspaces/{slug}` (`{slug, default_branch, org_slug,
head_sha, ...}`); `POST .../sync` answers each branch's sync result
(`up_to_date`, `fast_forward`, `ahead`, `diverged`, `reset`,
`name_conflict`); the policy is `GET .../policy` (`{revision, default,
rules: [{name, paths, exclude, require}]}`, a requirement being `{approvals,
approvers, checks, fresh_checks, block}`) and is written with
`PUT .../policy` and `If-Match: <revision>`; issues are
`GET .../issues?state=open`; git is served at `<hub>/git/<org>/<slug>.git`
with HTTP Basic `x:<token>`.

## Requirements

The general rules of the MVP PRD and of `02` hold: apikit's error envelope,
`401` without a credential, the team's endpoints checked for membership,
then the PAT scope, then the Admin role; a refused call changes nothing.
Registering, changing, rechecking and protecting a workspace need the scope
`workspaces:admin` and the Admin role; reading workspaces needs
`team:read`.

### Registration and its checks

An Admin registers a workspace with a name (`^[a-z0-9][a-z0-9-]{0,62}$`,
unique), a hub (`parley`, `github` or `git`), the repository (a Parley
workspace slug, a GitHub `owner/name`, or a Git clone URL), the hub's URL
(required for Parley; for GitHub it defaults to `https://api.github.com`),
the default branch, the health command, its timeout in seconds (1 to 3600,
default 600), the workspace image (an OCI image reference), the credential
(a token, required for Parley and GitHub, optional for Git), and optionally
the protected paths to start with, `adopt_policy`, `accept_weak_policy` and
the models.

Registration runs four checks in this order and stops at the first that
fails, storing nothing and answering `400` "check <name> failed: <reason>":
`reachable` (the credential reads the repository), `default_branch` (the
default branch exists and follows origin: on Parley a sync answers it
`up_to_date`, `fast_forward` or `ahead`), `health` (the health command,
run with `sh -c` in a container from the workspace image on a fresh clone
of the default branch's head, exits 0 within its timeout; the reason holds
its exit code and its last 20 lines of output, or "timed out after <n> s"),
and `policy`. A workspace that passes answers `201` with the workspace; its
credential is stored encrypted and never shown. A registration with no
protected path also answers one warning line, "every change lands without
a person: no path is protected".

### Landing policy and guarantee

Outpost's checks are `outpost-gate`, `outpost-review` and `outpost-release`.
On Parley the `policy` check passes when the policy's default requirement
and every rule that does not block require all three; with `adopt_policy`
Outpost first writes them there (and `fresh_checks`); without it, a policy
lacking them fails the check. On GitHub the check reads the default
branch's protection: when it does not require the three checks the
workspace still registers, for tasks only — it shows the checks branch
protection must require and that it accepts no work items, with the reason
"branch protection does not require Outpost's checks" — unless the Admin
registers with `accept_weak_policy`, which is recorded in the audit log and
shown on the workspace. On plain Git the policy is Outpost's own and the
check passes.

Each workspace shows its guarantee: Parley "nobody can bypass the policy",
GitHub "people with admin rights can bypass it", plain Git "anyone with push
rights can bypass it".

### Protected paths

An Admin protects a glob (`**` matches across directories) either with an
approver, a member whose approval a change touching it waits for, or as
blocked, so that a change touching it never lands. On Parley the rule is
also written into the hub's policy, named `outpost-<rule id>`, requiring
the three checks and, when blocked, `block`. The workspace lists its rules,
Outpost's and, on Parley, the hub's own (read-only). Unprotecting a glob
removes the rule Outpost wrote for it (and its Parley rule); a glob no
Outpost rule protects answers `404`, whatever the hub's own policy holds.

### State, capabilities and an absent hub

A workspace's state is `green`, `red` or `held`, stored and kept across
restarts; a new workspace is `green`. An Admin's recheck runs the four
checks again on the stored workspace and sets the state: `red` with the
health reason when `health` fails, `held` with the policy reason when
`policy` no longer holds, else `green`. Each hub kind reports its
capabilities — `issues`, `ci`, `forks` — and each unavailable one with its
reason (plain Git: "plain Git has no issues", "plain Git reports no CI";
GitHub and plain Git: "this hub has no forks; task branches are used").
Listing a workspace's open issues on a hub without issues answers `409`
"capability issues unavailable: <reason>".

When a hub does not answer within 10 seconds, every call that needs it
answers `503` "hub <name> unreachable: <reason>" and every other call keeps
answering; when it answers again, the same call succeeds. When the
container engine does not answer, the calls that need it answer `503`
"container engine unreachable: <reason>".

### Workspace settings and secret scopes

An Admin changes a workspace's models — a model and optionally a provider
for each of the roles `planner`, `implementer` and `reviewer` — its health
command and timeout, its image and whether it is paused. A team secret may
name the workspaces it applies to; it then reaches only sessions in those
workspaces, and an unknown workspace id answers `400`. The session preview
takes the workspace.

### The CLI

`outpost workspaces register|list|show|set|recheck|protect|unprotect|issues`
call these endpoints; `register` reads the credential from standard input
or `--credential-file`, never from an argument.

End-to-end: an Admin registers a Parley workspace with `adopt_policy` and a
blocked path; Outpost checks it, writes the checks and the rule into the
hub's policy and stores it; a member lists it and sees "nobody can bypass
the policy". And: an Admin registers a GitHub repository whose branch
protection lacks the checks; it is stored for tasks only; an Admin
rechecks it after the health command breaks and it turns `red`.

## Design Decisions

1. The container engine is Podman, reached through its libpod REST API on
   a socket given by `--engine-socket` or `OUTPOST_ENGINE_SOCKET`, else
   `CONTAINER_HOST`, else `unix:///run/podman/podman.sock` (the user's
   decision: Podman only). compose mounts the host's socket. Tests use an
   in-process engine that runs the command on the host in a temporary
   directory; the Podman engine is tested behind the build tag `podman`,
   like `test/compose`.
2. The health check clones the repository inside a first container that
   alone receives the credential, into a volume the health container then
   mounts without it, so a health command never sees the hub's token.
3. A protected path's approval is enforced by Outpost's release check on
   every hub; on Parley the rule is also written into the hub's policy so
   the hub refuses to land a blocked path without Outpost.
4. GitLab is refused until `17`, so a hub kind is never half supported.
5. Registration is synchronous and waits for the health command, at most
   its timeout, because the PRD answers its failures with `400`.
6. A Parley branch `ahead` of origin follows it: its commits are pushed by
   landing, as nightshift does.
7. Globs use `github.com/bmatcuk/doublestar/v4`, the matching Parley's and
   GitHub's path rules resemble, so one rule reads the same on every hub.
8. The workspace image must hold `git` and `sh`: the clone runs in it, as
   every later step does, so there is no second image to keep in step.
9. Git credentials reach git as an `http.extraHeader` set through
   `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_0` and `GIT_CONFIG_VALUE_0`, never in a
   URL or a file, so they leave no trace in the clone.
10. A GitHub workspace is never `held`: its branch protection only decides
    whether work items are allowed, and a recheck recomputes that.
11. Workspace write routes need `workspaces:admin` and the Admin role, not
    `team:admin`; `team.RequireAdminRole` checks the role alone.
12. A workspace is addressed by id or by name in every route, so the CLI
    sends one request per command.

13. The outpost service in `compose.yaml` runs as uid 0 inside its own
    container: holding the engine socket is root on that engine whatever the
    uid, and on rootless Podman uid 0 maps to the invoking user.
14. A plain Git credential is sent as HTTP Basic with `credential_user`
    (default `git`); a GitHub workspace's `hub_url` is its API base URL.
15. Parley's wire shapes follow nightshift's fake hub, which mirrors Parley;
    GitHub's follow its documented REST shapes (error `message`, both
    `contexts` and `checks` of required status checks, pull requests left
    out of issues, pages followed).

## Dependencies

- `02_server_team_and_sign_in` (active, implemented): server, team, scopes,
  OpenAPI document, CLI, test servers.
- `03_agent_accounts_secrets_and_audit` (active once activated; implemented
  before this one): the vault for credentials, team secrets and
  `secrets.ForSession`, the session preview, the audit log.
- Parley's REST API; GitHub's REST API (`GET /repos/{owner}/{repo}`,
  `GET /repos/{owner}/{repo}/branches/{branch}`,
  `GET /repos/{owner}/{repo}/branches/{branch}/protection/required_status_checks`,
  `GET /repos/{owner}/{repo}/issues`); `git`; Podman's libpod REST API.

## Verified External API

Read in `agent-fox-dev/nightshift` and `agent-fox-dev/parley`: Parley's
routes and fields listed in Background (`nightshift/internal/hub/*.go`,
`nightshift/internal/policy/*.go`, `parley/docs/api.md`).

**unverified**: GitHub's REST API, Podman's libpod REST API
(`/v4.0.0/libpod/_ping`, `images/pull`, `containers/create`,
`containers/{id}/start`, `.../wait`, `.../logs`, `volumes/create`), and
`github.com/bmatcuk/doublestar/v4` (`Match`, `ValidatePattern`).

## Glossary

- **workspace**: a repository on a hub registered with Outpost, with its
  default branch, health command, image, policy, state and settings.
- **hub**: the system holding the repository and its changes: Parley,
  GitHub or plain Git here, GitLab later.
- **guarantee**: who can land a change without Outpost's checks on the
  workspace's hub.
- **recheck**: running a registered workspace's four checks again and
  setting its state from them.

---
spec_id: "07"
spec_name: "sleep_wake_and_waiting"
title: "Let idle task containers sleep, wake them when needed, and let agents wait for time and CI"
status: "archived"
created_at: "2026-12-19T17:27:50Z"
intent_hash: "5b675ecccf3265b9bf295262f6f48326098a874faf9b26cb4abe64f8a68af81c"
contract_hash:
  requirements.json: "8b23e1ed83838ea9e4eea091d29b4bde142ff8e71b5a5d72cf40dbb6f8049738"
  tasks.json: "8018c3fe1280877689e6267edae4c1a0bff050d5dcd362739f87965a8fa44ccb"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---

# Let idle task containers sleep, wake them when needed, and let agents wait for time and CI

## Intent

An idle container costs memory and a slot of the awake limit while nobody
needs it, and an agent that has to wait for an hour or for CI should not
keep one awake. This package stops a task's container when its agent and
its people have been idle long enough, keeps everything that matters on
the volume, and wakes it on anything that needs it: a message, a preview or
terminal being opened, a check-in falling due or a CI result arriving. It
gives agents check-ins and `wait_for_ci`, restarts the repository's
declared services on every wake, and serves those services as previews and
the container as a terminal, both behind sign-in.

## Goals

- A task whose agent has been idle for its idle timeout (5, 10, 15 or 30
  minutes, default 5) and on which no client has acted for 15 minutes is
  asleep: no container, files, branch and transcript intact.
- A message, a preview or terminal opened, a due check-in or a CI result
  wakes it; the services of `.agents/services.yaml` are running again
  before the woken turn starts.
- A check-in once up to 7 days ahead, or repeating every 5 minutes or more
  for up to 7 days, resumes the agent with its full conversation when due.
- `wait_for_ci(ref)` resumes the agent with the CI result, or with a
  timeout notice after 60 minutes; a newer push replaces the wait.

## Non-goals

- Notifying people of a check-in that fails or needs input, and of other
  events: `08`.
- Notes and Drivers, which also wake a task and use the terminal: `10`.
  Here only the owner opens previews and the terminal.
- Gate results and item steps, which also wake containers: `12`–`13` call
  this package's `Wake`.

## Background

Package `05` runs a task's session through `tasks.Runner` (`Admit`,
`Start`) in one container `outpost-task-<n>` with its volume at `/outpost`
(repository `/outpost/repo`, home `/outpost/home`), execs as uid 1000, task
states `queued`, `starting`, `working`, `idle`, `failed`, `archived`,
queued messages delivered turn by turn, and the awake limit. Package `06`
records events, issues a session token when a session starts and revokes
it when the session ends, and registers MCP tools with `mcp.Register`.
Package `04` gives the hubs (`internal/hub`) with the capability `ci`
(Parley and GitHub; not plain Git) and the engine (`internal/engine`,
Podman through its socket).

## Requirements

### Sleep

Each task has an idle timeout, set by its owner to 5, 10, 15 or 30
minutes (default 5). A client acts on a task when a person's credential
calls one of its routes, or holds its stream, a preview or its terminal
open. When the task is `idle`, its agent's last turn ended at least the
idle timeout ago, no client has acted for 15 minutes and no terminal is
open, Outpost stops and removes its container, ends its session (its
token is revoked), keeps its volume, sets it `asleep` and appends a notice.
Background programs stop. An asleep task does not count against the
awake limit.

### Wake

A message to an asleep task, a preview or the terminal opened, a due
check-in and a CI result wake it: the task is admitted like a new start
(queued at the limit), its container starts again through the runner,
`.agents/resume` runs, the services start, and then the waking message or
result is delivered as the next turn. The transcript records what woke it.
Later packages wake a task through `tasks.Wake(ctx, n, reason)`.

### Check-ins

An agent schedules a check-in through MCP (`schedule_checkin`), or the
owner through `POST /api/v1/tasks/<n>/checkins`: `at` or `in_minutes`, an
optional `every_minutes` with `until`, and a note. A single check-in is at
most 7 days ahead; a repeating one repeats every 5 minutes or more until
at most 7 days from its creation. When one falls due, Outpost wakes the
task and delivers `Check-in: <note>` as a queued message authored by
Outpost, so the agent resumes with its whole conversation. Check-ins are
listed and cancelled (`list_checkins`, `cancel_checkin`, and the REST
routes). Archiving cancels them; sleeping does not. A check-in that fell
due while the server was down is delivered once on start, and a repeating
one goes on from the next time after now.

### CI waits

`wait_for_ci(ref)` (MCP) and `POST /api/v1/tasks/<n>/ci-waits {ref}`
resolve the ref's head commit on the workspace's hub and wait for its CI.
Outpost asks the hub every minute; the task may sleep meanwhile. A passed
or failed result wakes it with `CI for <ref> at <sha7>: passed|failed`
and each check's name and conclusion; after 60 minutes without one,
`No CI result for <ref> at <sha7> after 60 minutes`. When the ref's head
moves while waiting, the wait follows the new commit and its 60 minutes
start again, with a notice. A workspace whose hub has no CI answers `409`
"capability ci unavailable: plain Git reports no CI".

### Services and previews

`.agents/services.yaml` declares `services: [{name, command, port}]`
(`name` `^[a-z0-9-]{1,32}$`, `port` 1–65535, optional). After
`.agents/resume` on every start and wake, each service's command is
started in the background with the session's environment, its output
written to `/outpost/home/.outpost/services/<name>.log`. An invalid file
is reported as a notice and starts nothing. `GET /api/v1/tasks/<n>/services`
lists them. The owner opens a preview of a service's port with
`POST /api/v1/tasks/<n>/previews {port}`, answered with a URL
`/p/<ticket>/` valid 8 hours; requests under it are proxied to that port
in the container, waking the task when asleep. A port no service declares
answers `400` "port <p> is not a service of this task"; an unknown,
expired or revoked ticket answers `404` "preview not found".

### Terminal and CLI

`POST /api/v1/tasks/<n>/terminal` answers a URL `/t/<ticket>` usable once
within 5 minutes; a WebSocket opened on it runs a login shell as uid 1000
in `/outpost/repo` with a terminal, binary frames carrying input and
output and a text frame `{"resize": {"cols", "rows"}}` resizing it. The
CLI adds `outpost tasks set <n> --idle-timeout`, `checkins`, `checkin`,
`uncheckin`, `wait-ci`, `services`, `preview` and `terminal`.

End-to-end: a task sleeps after its idle timeout, a message wakes it, its
service is running again and the agent answers; and an agent waits for CI,
the task sleeps, the hub reports CI passed, and the agent resumes with the
result.

## Design Decisions

1. A sleeping task's container is removed, not paused: the volume keeps
   everything the PRD keeps, and a wake is an ordinary start through the
   runner, so one code path handles start, retry and wake.
2. The idle timeout belongs to the task and is changed with
   `PATCH /api/v1/tasks/<n>` by its owner.
3. A check-in and a CI result reach the agent as messages authored by
   `outpost` through `tasks.SendSystem`, which follows the rules of people's
   messages: at once to an idle task, behind a running turn, waking an
   asleep one.
4. Previews and the terminal use single-purpose tickets, because browsers
   cannot send an `Authorization` header to an iframe or a WebSocket; a
   ticket is minted only by a signed-in caller and is bound to them, the
   task and the port.
5. Task containers join the Podman network named by `--task-network`
   (`OUTPOST_TASK_NETWORK`, default `outpost`), which `compose.yaml`
   declares with that name and joins, so Outpost reaches a service by the
   container's address on it; a server outside that network answers
   `502` "preview unreachable: <reason>".
6. The WebSocket library is `github.com/coder/websocket`.
7. Every timer (`SleepCheckEvery` 1 min, `CheckinTick` 30 s,
   `CIPollEvery` 60 s), the clock (`Now`) and `IdleScale` (1) are
   `server.Options` fields with those defaults, so tests run them fast; the
   built binary sets them only in the `e2e_local` build.
8. A stream, terminal or preview request keeps its task awake while open,
   and its closing is the client's last action; a script running keeps it
   awake too.
9. A task's declared services are stored with it at each start, so they
   answer while it sleeps.

## Dependencies

- `02_server_team_and_sign_in`: server, scopes, CLI.
- `04_workspaces_and_hubs`: hubs and their capability `ci`, the engine.
- `05_task_sessions`: tasks, the runner, messages, the awake limit.
- `06_event_stream_and_mcp`: events, session tokens, MCP tools.

## Verified External API

Read from Parley's API reference (`docs/api.md` in agent-fox-dev/parley):
`GET /api/v1/workspaces/{slug}/scm/refs/{name}` (`404 ref_not_found`),
`GET /api/v1/workspaces/{slug}/changes` with `source_workspace` and
`state`, and `GET .../changes/{number}/checks?version=` with `status`
`pending|passed|failed`; Parley reports checks per change version, not per
commit.

**unverified**: GitHub's `GET /repos/{owner}/{repo}/commits/{ref}` (and its
422 for an unknown ref) and `GET /repos/{owner}/{repo}/commits/{sha}/check-runs`
with `status` and `conclusion`; Podman's exec with a terminal
and resize (`/libpod/exec/{id}/resize`) and container inspect for the
network address; `github.com/coder/websocket`'s `Accept` and `Conn`.

## Glossary

- **asleep**: a task whose container was removed for idleness, its volume
  kept.
- **wake**: starting an asleep task's container again and delivering what
  woke it.
- **check-in**: a scheduled message that resumes the agent.
- **ticket**: a short-lived secret in a URL granting one preview or one
  terminal.

---
spec_id: "05"
spec_name: "task_sessions"
title: "Run a member's agent task in its own container"
status: "archived"
created_at: "2026-12-19T17:09:32Z"
intent_hash: "4b6c8621bc4498f2a805bacca235d7b691a0a170d0612730105196d06348c484"
contract_hash:
  requirements.json: "ca0ed977e913f16a2a3aefa10c12a780c62e93be2aa9d9de31668da477815caa"
  tasks.json: "33f0b73cdca35ae02d0a60e7a279bca68c429cdf5fe129fd5237cae27481f499"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---

# Run a member's agent task in its own container

## Intent

A member hands a piece of software work to a coding agent by starting a
task, and the agent must work on its own branch, in a container of its own,
with the member's account and secrets and nobody else's, and keep working
when nobody is watching. This package creates tasks, starts each one's
session in an isolated container from its workspace's image, prepares the
workspace with the repository's own scripts, runs Claude Code or Codex on
the member's prompt, keeps the whole transcript, takes the member's
follow-up messages between turns or during one, and archives a task without
losing its record.

## Goals

- A member creates a task with a workspace, an agent, a model and a prompt;
  the agent's first output appears in the transcript within 30 s when the
  image is cached.
- Every task works on its own branch `outpost/<task number>` (on Parley, in
  its own task fork), in one container with one persistent volume, with
  CPU and memory limits, rootless and without the engine's socket.
- `.agents/setup` runs once on a new volume, `.agents/resume` on every
  start; only `.agents/resume` and the agent receive secrets.
- The transcript holds every turn, message, script result and notice in
  order, and is read back with paging.
- A message sent while the agent is busy waits for the next turn; a steered
  message reaches the agent during the current turn.
- More awake containers than the limit queue the task instead of failing it.

## Non-goals

- The live event stream and MCP: `06 event_stream_and_mcp`. Here the
  transcript is read with paging.
- Stopping an idle container and waking it, check-ins, `wait_for_ci`,
  `.agents/services.yaml`, previews and the terminal: `07`.
- Display statuses (`Needs you`, `Waiting on <name>`, `Verified`, ...),
  requests and decisions: `08`. Here a task has a state.
- Permission modes and the reviewer of risky actions: `09`. Here every
  session runs as `full`.
- Sharing, Drivers and Watchers, notes and take-over: `10`. Here only the
  owner reads and drives a task.
- Work items: `11`–`13`.

## Background

Packages `02`–`04` give the server and team (`internal/server`,
`internal/team`), agent accounts with `accounts.Resolve` and its
`ErrNoAccount` ("connect an account for <agent>"), secrets with
`secrets.ForSession(ctx, db, v, ownerID, workspaceID)`, the vault, the audit
log with `audit.Record` (`internal/accounts`, `internal/secrets`,
`internal/vault`, `internal/audit`), and workspaces with their hubs and the
container engine (`internal/workspaces`, `internal/hub`, `internal/engine`
with Podman and the in-process `enginetest.Local`), the scopes `tasks:read`
and `tasks:drive`, the OpenAPI document and the CLI.

Claude Code 2.1 runs headless with `claude -p --input-format stream-json
--output-format stream-json --verbose --model <model> --session-id <uuid>`
and continues a conversation with `--resume <uuid>`; it reads an API key
from `ANTHROPIC_API_KEY` and a subscription's long-lived token (from
`claude setup-token`) from `CLAUDE_CODE_OAUTH_TOKEN`. nightshift ran it the
same way, writing each stdout line to the transcript.

## Requirements

The general rules hold (apikit's envelope, `401`, membership, then the PAT
scope, `404` for an unknown id, `400` naming the field, a refused call
changes nothing). Reading a task needs `tasks:read`; creating and driving
one needs `tasks:drive`. In this package a task is private: anyone but its
owner is answered `404` "task not found".

### Creating a task and starting its session

A member creates a task with a workspace (its id or name), an optional
base branch (default: the workspace's default branch), an agent
(`claude-code` or `codex`), a model (1 to 128 characters), a prompt (1 to
100000 bytes) and an optional title (default: the prompt's first non-blank
line, cut to 200 characters). The task gets the next task number of the
install. Before creating anything Outpost resolves the member's account for
the agent; with none it answers `409` "connect an account for <agent>".

Starting a session: Outpost creates the task's volume, starts a container
from the workspace image with the volume at `/outpost` (repository at
`/outpost/repo`, home at `/outpost/home`), clones the base branch and
creates the branch `outpost/<number>` (on Parley in the task fork
`<workspace>--t<number>`), runs the scripts, then starts the agent with the
prompt and the member's account. The container runs rootless, without the
engine's socket, with the CPU and memory limits of the server's settings
(default 2 CPUs, 4096 MB), and mounts no other task's volume.

### Workspace scripts

On a new volume Outpost runs `.agents/setup` when the repository has it,
then `.agents/resume` when it has it; on every later start only
`.agents/resume`. `.agents/resume` and the agent receive the session's
secrets (`secrets.ForSession` for the owner and the workspace) as
environment variables; `.agents/setup` and the clone receive none. A script
that exits non-zero is shown in the task (its name, exit code and last 200
lines) and in the transcript, and the task goes on. Outpost never reruns
`.agents/setup` by itself; the owner can ask for it. Each secret a session
receives and a team key it runs on are recorded in the audit log
(`secret.use`, `team_account.use`).

### The agent and its transcript

Outpost runs the agent CLI inside the container with the member's
credential and the secrets in its environment, turn by turn, and keeps
running it with no client connected. Every event the agent writes, every
message a person sends, every script result and every notice Outpost adds
is stored in the transcript in order, each with a sequence number, a time,
a kind (`user`, `agent`, `tool`, `result`, `script`, `notice`) and, for a
message, its author. A member reads the transcript after a sequence number,
at most 500 events per page (default 200). The task's state is `queued`,
`starting`, `working`, `idle`, `failed` or `archived`. When the server
restarts during a turn, the task becomes `idle` with a notice, and the next
message continues the same conversation.

### Messages

The owner sends a message with a mode, `queue` (default) or `steer`. A
queued message to an idle agent starts a turn at once; to a busy agent it
waits, in order, for the next turn. A steered message to a busy Claude Code
agent is delivered during the current turn; Codex takes messages only
between turns, so steering a busy Codex task answers `409` "codex takes
messages between turns; send it queued". A queued message can be withdrawn
by its sender before its turn. A message to an archived task answers `409`
"task is archived".

### Failures and limits

When the image cannot be pulled or the container cannot start, the task
becomes `failed` with the engine's message, and the owner's retry starts
it again. When as many task containers are awake as the limit (default 40,
setting `OUTPOST_MAX_AWAKE`), a new task waits as `queued` and starts, in
creation order, when one stops.

### Archive and the CLI

Archiving a task stops its container and keeps its volume for 30 days;
after that the volume is deleted, and the task and its transcript stay
readable. `outpost tasks create|list|show|send|withdraw|retry|setup|archive|transcript`
call these endpoints; `create` reads the prompt from `--prompt` or standard
input.

End-to-end: a member creates a task; its container starts, `.agents/setup`
and `.agents/resume` run, the agent answers the prompt; the member sends a
message while the agent is busy and it is answered in the next turn; the
transcript holds all of it in order. And: with the limit at one awake
container, a second task waits `queued` and starts when the first is
archived.

## Design Decisions

1. The container's main process only waits; scripts and the agent run in it
   as engine execs, so the agent can be restarted turn by turn while the
   container, its files and background programs stay.
2. The volume is mounted at `/outpost`, the repository at `/outpost/repo`
   and `HOME` at `/outpost/home`, so the agent's own conversation state
   survives a container restart and "the repository's working tree" (used
   by `09`) is one directory.
3. Claude Code runs as one process per session with streaming input, so a
   steered message can be written to it mid-turn; Codex runs `codex exec
   --json` per turn and `codex exec resume <session>` after, and cannot be
   steered, so steering it is refused rather than silently queued.
4. A restart of the server ends the turn it interrupted (`idle` with a
   notice) instead of guessing whether the agent finished; the agent's
   conversation is resumed with the next message.
5. Credentials reach the agent as environment variables: `ANTHROPIC_API_KEY`
   or `CLAUDE_CODE_OAUTH_TOKEN` for Claude Code, `OPENAI_API_KEY` or
   `$HOME/.codex/auth.json` (mode 0600) for Codex.
6. Task numbers are one sequence per install, so `outpost/<number>` never
   collides across workspaces.
7. Tests run the session against a fake agent that speaks Claude Code's
   stream-json on the in-process engine, and against Podman behind the
   build tag `podman`.

8. Every session in this package runs as `full`: Claude Code with
   `--permission-mode bypassPermissions` and Codex with
   `--dangerously-bypass-approvals-and-sandbox`, because the container, not
   the agent CLI, is the boundary; `09` adds `auto`.
9. Codex chooses its own session id; Outpost reads it from the
   `thread.started` line and resumes with it.
10. "Rootless" means a private user namespace (`userns auto`): root inside
    the container is an unprivileged user on the host; containers are never
    privileged, add no capabilities and mount only their named volume, with
    the option `idmap`, so the volume's files keep the ids seen inside the
    container across the task's containers, whose host mappings differ.
11. Admission to the awake limit is decided under one mutex when a task is
    created or a slot frees; each start then runs in its own goroutine.

12. Scripts, services and agents run as uid 1000 with `HOME=/outpost/home`;
    Claude Code refuses to skip permissions as root, and every start chowns
    `/outpost` to that user when it is not already its owner.
13. Outpost's own variables (HOME, PATH, `OUTPOST_*`, the agent's credential
    variable) win over a secret of the same name, which is left out with a
    notice.
14. A server restart replaces the container of a task that was working, so
    the interrupted agent cannot run on beside its resumed self.
15. Steering writes the message to the agent's input during the turn; what
    the agent does with input read mid-turn is the agent's behaviour. A
    steered message to a task with no turn running is an ordinary message.
16. Every message, turn start and queued delivery of a task is decided
    under that task's lock, and every stop Outpost causes is marked
    expected, so an agent exit is a failure only when nobody caused it.

## Dependencies

- `02_server_team_and_sign_in`: server, team, scopes `tasks:read` and
  `tasks:drive`, CLI, test servers.
- `03_agent_accounts_secrets_and_audit`: `accounts.Resolve`, the vault,
  `secrets.ForSession`, `audit.Record`.
- `04_workspaces_and_hubs`: workspaces, `internal/hub` (forks on Parley),
  `internal/engine`.
- Claude Code and Codex CLIs, run headless inside the workspace image.

## Verified External API

Read from `claude --help` (Claude Code 2.1.353): `-p/--print`,
`--input-format stream-json`, `--output-format stream-json`, `--verbose`,
`--model <model>`, `--session-id <uuid>`, `--resume <session-id>`,
`claude setup-token`.

**unverified**: the stream-json event shapes (`system` with `session_id`,
`assistant`, `user`, `result`) as nightshift reads them, and Claude Code's
`--permission-mode bypassPermissions` (read from `claude --help`); the Codex CLI
(`codex exec --json`, `codex exec resume`, `--dangerously-bypass-approvals-and-sandbox`, the
`thread.started` line; Codex is not installed here); Podman's exec API
(`/libpod/containers/{id}/exec`, `/libpod/exec/{id}/start`,
`/libpod/exec/{id}/json` with `Pid`) and the volume mount option `idmap`;
the stream-json user line Claude Code reads on stdin; the codex item types
(`agent_message`, `command_execution`, `mcp_tool_call`, `file_change`).

Read from Parley's API reference (`docs/api.md` in agent-fox-dev/parley):
a task fork's slug is `<parent>--<name>`. **unverified**: the answer of
`POST /api/v1/workspaces/{slug}/forks` to a name that exists.

## Glossary

- **task**: an interactive agent session on a branch, moved turn by turn by
  people.
- **session**: one run of an agent in its own container, for a task.
- **turn**: one exchange from a message to the agent's result.
- **steer**: delivering a message to the agent during its current turn.
- **awake**: a task whose container is running.

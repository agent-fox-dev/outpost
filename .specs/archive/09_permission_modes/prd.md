---
spec_id: "09"
spec_name: "permission_modes"
title: "Check an agent's risky actions with a reviewer and a person in auto mode"
status: "archived"
created_at: "2026-12-19T17:43:43Z"
intent_hash: "fc2cf764beb683a4a261db55772fbb8b108c55b021dc94eadbfda5b36172557e"
contract_hash:
  requirements.json: "9ec94dc4ddccd6929cec1cc2852b0ed35b2d160fe9b8246a349906d5c2d4f10e"
  tasks.json: "4594ef1d31b4d4d372dc5ce89ab8bbc5274d56f5d9bcd358979fb35ab322f16a"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---

# Check an agent's risky actions with a reviewer and a person in auto mode

## Intent

An interactive agent runs with every permission inside its container, so
the three actions that reach beyond the task, a push to someone else's
branch, a request to a host the workspace does not trust and a write
outside the repository, happen unseen. This package gives every task a
permission mode, `auto` or `full`. In `auto`, Outpost holds each risky
action, asks an AI reviewer with a fresh context, and when the reviewer
refuses or does not answer within 60 seconds asks the task's owner; the
action runs only once allowed. Every risky action and every verdict is
recorded in the transcript.

## Goals

- A claude-code task in `auto` never pushes to a branch other than its own,
  writes outside `/outpost/repo` or reaches a host its workspace does not
  allow through a tool call, unless the reviewer or the owner allowed that
  action.
- The reviewer answers within 60 s; the owner's answer has no limit, and
  the action waits for it.
- In `full` every action runs, unchecked, as in package `05`.
- The transcript shows each risky action, the reviewer's verdict and the
  owner's answer.

## Non-goals

- Items' mode (default `full`): `11` stores it, using this package's
  settings and guard.
- Drivers answering risky-action requests: `10` adds them as addressees.
- Network isolation of containers. Outpost detects risky actions; the
  container stays the boundary.

## Background

Package `05` starts claude-code with `--permission-mode bypassPermissions`
and codex with `--dangerously-bypass-approvals-and-sandbox` inside a
container where everything runs as uid 1000 in `/outpost/repo`, the branch
being `outpost/<n>`. Package `06` gives each session a token limited to its
task and the session URL. Package `08` gives requests addressed to people,
their answers and the inbox. Package `04` gives each workspace models for
the roles planner, implementer and reviewer, and its hub (whose host the
task must reach).

Claude Code 2.1.353 loads extra settings with `--settings <file-or-json>`,
and its settings' `hooks.PreToolUse` runs a command before each tool call;
the command reads the call as JSON on standard input and may answer
`{"hookSpecificOutput": {"hookEventName": "PreToolUse",
"permissionDecision": "allow" | "deny", "permissionDecisionReason": ...}}`.
Codex's `exec` mode has no such hook.

## Requirements

### Modes

Each task has `mode`, `auto` or `full`, set at creation (`mode`, default
`auto`) or with `PATCH /api/v1/tasks/<n>` by its owner. A change applies
from the next turn: each turn records the mode it started with. A codex
task can only be `full`: asking for `auto` on one answers `400` "auto mode
needs claude-code; codex runs in full mode".

### The guard

Every claude-code session runs with a `PreToolUse` hook for every tool,
whose command is Outpost's own binary, copied into the volume
(`/outpost/home/.outpost/bin/outpost guard`), with a timeout of 7 days. The
guard sends the tool call to `POST /api/v1/tasks/<n>/guard` with the
session token and waits for the verdict, which it prints as the hook's
answer. In `full`, and for an action that is not risky, the answer is
`allow` at once.

### Risky actions

A tool call is classified by fixed rules:

- **push**: a `Bash` command that runs `git push` in any form other than
  pushing the session's own branch (`outpost/<n>`) to `origin`, or that
  passes `--no-verify` to git;
- **network**: a `WebFetch` whose URL's host the workspace does not allow,
  or a `Bash` command naming a URL (`scheme://host...`) whose host is not
  allowed, or running `curl`, `wget`, `ssh`, `scp`, `rsync`, `nc` or
  `git clone|fetch|pull|ls-remote` against such a host;
- **write**: a `Write`, `Edit`, `MultiEdit` or `NotebookEdit` whose file is
  outside `/outpost/repo`, or a `Bash` command that redirects to, or runs
  `cp`, `mv`, `rm`, `mkdir`, `touch`, `tee`, `ln`, `chmod`, `chown` or
  `install` on, an absolute or `~` path outside `/outpost/repo` other than
  `/dev/null`, `/dev/stdout` and `/dev/stderr`.

A workspace allows its hub's host, the session URL's host, the hosts of
the agents' providers (`api.anthropic.com`, `api.openai.com`) and the
hosts an Admin lists in its `allowed_hosts` (exact names or `*.domain`).

### The reviewer and the owner

A risky action goes first to the reviewer: one fresh `claude -p` run in
the task's container with the workspace's reviewer model and the owner's
claude-code account, given the action, the task's title and its prompt,
which answers `{"verdict": "allow" | "refuse", "reason"}`. An allow within
60 s lets the action run. A refusal, any other answer or no answer within
60 s becomes a request to the task's owner, kind `confirm`, question
`Allow <kind>: <summary>?`, listed in their inbox; `yes` lets it run, `no`
refuses it. The agent receives a refusal as the hook's `deny` with the
reason.

### Backstops

Git's `pre-push` hook of `/outpost/repo` (set through `core.hooksPath` in
the repository's config) runs the guard for each pushed ref, so a push
from a script is checked like a tool call. Sessions in `auto` get
`HTTP_PROXY` and `HTTPS_PROXY` pointing at Outpost's egress proxy, which
lets through only the allowed hosts and the hosts allowed for the task by
a verdict, and answers others `403` after sending them to the reviewer and
the owner like a tool call; once allowed, the host stays allowed for the
task.

### Transcript and CLI

Each risky action is a transcript event `guard` {id, kind, summary, state,
by, reason}, appended when it is held and again when it is decided.
`outpost tasks set <n> --mode`, `outpost tasks create --mode` and
`outpost workspaces set <ref> --allowed-hosts`.

End-to-end: a task in `auto` tries to push to `main`; the reviewer
refuses; the owner sees the request and answers `no`; the agent gets the
refusal and the push never ran; and a write outside the repository is
allowed by the reviewer and runs.

## Design Decisions

1. Detection happens at the agent's pre-tool hook, git's pre-push hook and
   an egress proxy for programs that honour the proxy variables; Outpost
   does not isolate the container's network, so a program that ignores
   the proxy reaches the network unchecked. The container is the boundary.
2. Codex runs in `full` only, because `codex exec` offers no hook that can
   hold an action while a person decides.
3. The guard is Outpost's own binary (`outpost guard`), copied into the
   volume, because a workspace image promises only `git` and `sh`.
4. The guard polls (`GET /api/v1/tasks/<n>/guard/<id>?wait=60`) rather
   than holding one request open, so a held action survives timeouts and
   the session token's renewal; a server restart ends the agent's
   sessions, so the actions held then are refused with "the session
   ended".
5. A network action refused at the proxy cannot wait; the program gets
   `403` with the request's id and retries once a person allowed the host.
6. The reviewer runs in the task's container with the owner's account, so
   it sees what the agent sees and costs the owner, not the team.
7. A refused action is refused for that call only; the agent may ask
   again, and each attempt is a new risky action.
8. The repository's `.git` and `.claude` count as outside it, `git config`
   writes and `git -c` count as pushes, and the hooks path is also given
   through `GIT_CONFIG_*` in the agent's environment, so the agent cannot
   switch off the pre-push backstop from inside the repository.
9. The reviewer runs in an empty directory with `--setting-sources user`,
   so nothing the agent wrote into the repository reaches its context.
10. Every claude-code session runs with `--setting-sources user`, whatever
   its mode, because the mode may change between turns of one process.

## Dependencies

- `04_workspaces_and_hubs`: workspaces, their reviewer model, the hub's
  host.
- `05_task_sessions`: tasks, the runner and the claude-code driver.
- `06_event_stream_and_mcp`: session tokens and the session URL.
- `08_requests_decisions_and_notifications`: requests to the owner.

## Verified External API

Read from `claude --help` (Claude Code 2.1.353): `--settings
<file-or-json>`, `--setting-sources <sources>` (a comma-separated list of
`user`, `project` and `local`), `--permission-mode` with
`bypassPermissions`; the binary
holds the hook fields `hookSpecificOutput`, `permissionDecision` and
`permissionDecisionReason`.

**unverified**: the `PreToolUse` input fields (`tool_name`, `tool_input`,
`cwd`), that `deny` is honoured under `bypassPermissions`, and that a
hook's `timeout` of 604800 seconds is accepted.

## Glossary

- **mode**: `auto` or `full`, the permission mode of a task.
- **risky action**: a push, network request or write the rules above
  classify as reaching beyond the task.
- **guard**: the program that holds a tool call until Outpost's verdict.
- **verdict**: allow or refuse, by the reviewer or the owner.

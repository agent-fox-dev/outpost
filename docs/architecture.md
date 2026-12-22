# Architecture

Outpost is one Go binary. `outpost serve` runs an HTTP server on
[apikit](https://github.com/txsvc/apikit), which supplies users, API keys,
tokens, organizations, OAuth sign-in and the SQLite database; the team is one
apikit organization. Work runs in Podman containers the server drives through
the libpod REST API. The same binary is the command line, and inside a task's
container it is the guard.

- [Components](#components)
- [Package layout](#package-layout)
- [A task's session](#a-tasks-session)
- [A work item's sessions](#a-work-items-sessions)
- [Storage](#storage)
- [Events](#events)
- [Security model](#security-model)
- [Decision records](#decision-records)

## Components

```
            browser (/ui/)        outpost CLI        MCP clients
                   \                  |                 /
                    +---- HTTP API /api/v1 (apikit) ---+
                                      |
   +-----------+-----------+----------+----------+-----------+
   | team,     | workspaces| tasks    | items    | asks,     |
   | accounts, | (hubs)    | sessions | planning,| decisions,|
   | secrets,  |           | sharing  | gate,    | notify,   |
   | audit     |           |          | landing  | brief     |
   +-----------+-----------+----------+----------+-----------+
          |            |           |           |
      SQLite db     hubs:       Podman: task and item containers,
      (apikit)    GitHub,       health-check containers, volumes
                  GitLab,            |
                  Parley, Git   egress proxy (:3128) -> the network
```

- **The API server** serves `/api/v1`, the web UI under `/ui/`, previews
  under `/p/`, terminals under `/t/` and `/healthz`, `/readyz`.
- **The engine** runs one-shot containers (health checks, rule writing) and
  long-lived ones whose main process only waits, in which a session's
  scripts and agent run as execs.
- **The egress proxy** is the sessions' only proxied way out. It checks hosts
  against the permission mode and puts credentials in place of their
  placeholders.
- **Loops** run inside the server: sleeping idle tasks, check-ins, CI polls,
  the item loop (planning, implementation, gate, review, landing, verifying,
  publishing), issue updates, the daily brief, notification delivery and the
  sweeps of old volumes, events and audit entries.

## Package layout

| Package | Holds |
|---|---|
| `cmd/outpost` | The binary: `serve` and the command line |
| `api` | The OpenAPI document of the HTTP API |
| `internal/server` | Builds and runs the server on apikit, mounts every package's routes |
| `internal/cli` | The command tree: apikit's base commands and Outpost's |
| `internal/store` | Outpost's own tables in apikit's database |
| `internal/vault` | Values sealed under the secret key |
| `internal/team` | The team: members, roles, invites |
| `internal/accounts` | Agent accounts, team keys, the account a session runs on |
| `internal/secrets` | Personal and team secrets |
| `internal/audit` | The audit log |
| `internal/workspaces` | Registering and serving workspaces |
| `internal/hub` | The hubs: Parley, GitHub, GitLab, plain Git |
| `internal/engine` | Containers and volumes on Podman |
| `internal/tasks` | Tasks and their sessions, previews, terminals |
| `internal/agent` | Running Claude Code and Codex, mapping their output to transcript events |
| `internal/sessions` | Each session's token |
| `internal/guard` | Risky actions: holding, reviewing, asking the owner |
| `internal/intercept` | TLS interception and credential placeholders |
| `internal/delegation` | Offers, work made for someone, reassignment, spawned children |
| `internal/items` | Work items from plan to publish |
| `internal/specver` | Which `speca` versions are supported |
| `internal/asks`, `internal/decisions` | Requests and decisions |
| `internal/mentions`, `internal/notes` | Mentions and notes |
| `internal/notify` | Notifications, webhooks, the notify command |
| `internal/rules` | Answers recorded as rules |
| `internal/brief` | The daily brief and stats |
| `internal/events` | The event stream |
| `internal/mcp` | The MCP server |
| `internal/web` | The embedded web UI |
| `internal/clock` | The server's clock, which tests drive |
| `web/` | The web UI's source (React, Vite) |

Test helpers live in `internal/servertest`, `internal/testutil` and the
`*test` packages beside the code they fake (`agenttest`, `enginetest`).

## A task's session

1. **Create.** The task gets a number, the branch `outpost/<n>`, a volume
   `outpost-task-<n>` and, once a place under `--max-awake` is free, a
   container of the same name from the workspace's image.
2. **Clone.** The base branch is cloned into `/outpost/repo` with the hub's
   credential alone (on Parley from the task's fork `<workspace>--t<n>`) and
   checked out as `outpost/<n>`.
3. **Prepare.** On a new volume `.agents/setup` runs, then on every start
   `.agents/resume` and the services of `.agents/services.yaml`.
4. **Run.** The agent runs as an exec, as uid 1000 with `HOME=/outpost/home`:
   - Claude Code: `claude -p --input-format stream-json --output-format
     stream-json --verbose --permission-mode bypassPermissions --model
     <model> --mcp-config <the session's MCP server> --settings <the guard's
     hook> --setting-sources user --session-id <id>`, with `--resume <id>`
     once it has run; one process per session, reading messages on standard
     input.
   - Codex: `codex exec --json --dangerously-bypass-approvals-and-sandbox
     --model <model>`, one process per turn.
   Each line the agent writes becomes a transcript event.
5. **Sleep.** When idle long enough, the agent stops, the container is
   removed and the volume kept. The next wake creates the container again and
   resumes the conversation.
6. **Archive.** The container is removed; the volume is deleted 30 days
   later.

## A work item's sessions

Each item session runs in a container of the workspace's image on the volume
`outpost-item-<n>`, behind the egress proxy, as Claude Code on the owner's
account, with no MCP configuration and no session token. The planner runs
`/af-spec … --unattended`, the implementer `/af-impl … --unattended
--no-merge`, the gate `speca <NN> --gate full`. Outpost, not the agent, pushes
the branch `item-<n>` with the hub's credential, then counts what the hub
holds. The item loop starts each item's due step every 5 seconds.

## Storage

Everything lives in apikit's SQLite database: apikit's own tables (users,
keys, tokens, organizations) and Outpost's (`internal/store`), among them
workspaces, tasks, transcripts, messages, items, versions, lands, asks,
events and the audit log. Credentials, secret values, webhook secrets and the
proxy CA's key are sealed with AES-256-GCM under `secret.key`
(`internal/vault`). Repositories and agent state live in Podman volumes.

## Events

Every change a client follows is recorded as an event in the change's own
transaction (`internal/events`), so a client never sees an event for a change
that was rolled back. The stream filters events by what the caller may see,
resumes from an id, and keeps 7 days. Notifications are events on the
addressee's own stream.

## Security model

- **Containers** run in a user namespace of their own (`userns auto`, volumes
  mounted with `idmap`), unprivileged, with no added capability and nothing
  mounted but their volume.
- **Credentials** never enter a container. The session holds placeholders;
  the egress proxy terminates TLS for bound hosts with its own CA and puts
  the value in. See [Sandbox and credentials](sandbox-and-credentials.md).
- **Risky actions** in `auto` mode wait for a reviewer model and then the
  owner. The guard runs as Claude Code's `PreToolUse` hook and git's
  `pre-push` hook.
- **Tokens** are scoped. A session's token reaches only its task's routes.
- **The audit log** records every change to access, secrets and ownership in
  the change's own transaction.

## Decision records

[`docs/adr/`](adr/README.md) holds the decisions the code follows where the
specification said something else or nothing, one file per package.

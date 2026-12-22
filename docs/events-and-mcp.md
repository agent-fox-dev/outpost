# Events and MCP

Two interfaces besides the request-response API: an event stream that pushes
every change a member may see, and an MCP server that agents, inside a task
or outside, use to drive Outpost.

- [The event stream](#the-event-stream)
- [Event types](#event-types)
- [MCP](#mcp)
- [Session tokens](#session-tokens)

## The event stream

```sh
outpost events                 # everything you may see, one JSON object per line
outpost events --task 7        # one task's events
outpost events --after 1520    # resume after an event id
```

`GET /api/v1/events` is a server-sent event stream. Each event carries `id`,
`event` (its type) and one `data` line with `{id, at, type, task_number |
workspace_id, data}`.

- It starts after the `Last-Event-ID` header, else after `?after=<id>`, else
  with new events only. A new stream first sends its starting id with no
  data, so a client can resume from it.
- An idle stream sends `: keepalive` every 15 seconds.
- Events are kept 7 days. An older id answers 410 `event <id> is older than 7
  days; reload`: read the current state again and start afresh.
- A client more than 1000 events behind is disconnected; it reconnects with
  its `Last-Event-ID`.

`outpost events` reconnects by itself after the server ends a stream, from
the last event it printed.

## Event types

| Type | Data | Who sees it |
|---|---|---|
| `task.created` | `{number, title, workspace}` | Members with a role on the task |
| `task.state` | `{from, to}` | Members with a role on the task |
| `task.transcript` | `{seq, kind, author, data}` | Members with a role on the task |
| `task.message` | `{id, state}` | Members with a role on the task |
| `task.archived` | `{number, from}` | Members with a role on the task |
| `workspace.state` | `{workspace_id, from, to, reason}` | Every member |
| `item.created` | the item | Every member |
| `item.state` | `{number, from, to, hold, event}` | Every member |
| `item.reassigned` | `{number, owner}` | Every member |
| `notification.<type>` | `{id, type, title, body, link, browser}` | The member notified |

A credential without the token scope `tasks:read` gets no task event and no
notification.

## MCP

`POST /api/v1/mcp` is an MCP server (Streamable HTTP, JSON-RPC 2.0, protocol
`2025-06-18`, no sessions). Its tools:

| Tool | Does |
|---|---|
| `list_workspaces`, `get_workspace` | Read workspaces |
| `create_task`, `list_tasks`, `get_task`, `read_transcript` | Create and read tasks |
| `send_message`, `withdraw_message` | Talk to a task's agent |
| `archive_task` | Finish a task |
| `schedule_checkin`, `list_checkins`, `cancel_checkin` | Check-ins |
| `wait_for_ci` | Wait for a ref's CI |
| `request_human` | Ask a person; see [Requests](requests-and-notifications.md#requests) |
| `create_item`, `list_items`, `get_item` | Work items |
| `spawn_task` | Start a child of the calling task; see [Tasks](tasks.md#spawning-a-child) |

A tool call is the API request it names, made with the caller's credential and
permissions; an API error comes back as a tool result with `isError: true` and
the API's message. Requests and decisions are answered by people, never
through MCP.

To use it from an MCP client outside a task, point the client at
`<server>/api/v1/mcp` with `Authorization: Bearer <API key or token>`.

## Session tokens

Each task session gets a personal access token of the task's owner, with the
scopes `team:read`, `tasks:read` and `tasks:drive`, valid 24 hours and renewed
while the session runs. Outpost configures the agent's MCP client with it:
Claude Code through `--mcp-config`, Codex through its `config.toml`.

The token reaches only its own task's routes, `GET /workspaces`, the task's
event stream and `/mcp`; anything else answers 403 `this token is limited to
task <n>`. It cannot open previews or terminals, change the task's access or
mode, or answer requests and decisions. Archiving, a failed start and a retry
revoke it.

# The event stream and MCP: decisions the code follows

Package `06_event_stream_and_mcp`. Each entry is a rule the code follows where
the specification said something else or nothing, with where it lives.

## Recording events

- A change and its event share one transaction. `events.WithTx(ctx, db, fn)`
  opens it, runs `fn` and commits through `events.Commit`, which wakes the
  open streams after the commit. Every writer of a task or workspace change
  that publishes goes through it or calls `events.Publish` and
  `events.Commit` itself. (`internal/events/events.go`)
- Every transcript entry (a script's output, the agent's lines, a notice)
  is appended through `tasks.AppendEvent`, which publishes
  `task.transcript` in the entry's own transaction, so no entry is stored
  without its event. (`internal/tasks/transcript.go`)
- `task.state` is published only when the state really changes:
  `setState` compares the stored state first, and a move to the state the
  task is already in publishes nothing. Its data is `{from, to}`.
  (`internal/tasks/runner.go`, `setState`)
- `workspace.state` is published by `workspaces.SetState` when the state
  changes, with `{workspace_id, from, to, reason}`; a recheck writes the
  state through `events.WithTx` like any other change.
  (`internal/workspaces/state.go`)
- The other events' data: `task.created` `{number, title, workspace: {id,
  name}}`; `task.transcript` `{seq, kind, author, data}`; `task.message`
  `{id, state}`; `task.archived` `{number, from}`.
  (`internal/tasks/tasks.go`, `transcript.go`, `runner.go`, `archive.go`)
- Events are kept 7 days (`events.Retention`). The server prunes once at
  start and then every hour (`events.PruneEvery`); `Prune` deletes by
  `at` before the cutoff and raises `outpost_events_state.pruned_through`
  to the highest id it deleted. (`internal/events/prune.go`)
- The events tests share one server fixture and run serially: run in
  parallel with the rest of the suite they pushed an unrelated
  timing-bounded test past its bound. (`internal/events/*_test.go`)

## The stream

- `GET /api/v1/events` is behind team membership. It starts after
  `Last-Event-ID`, else the `after` query parameter, else at the newest
  event (new events only). An id below `pruned_through` answers 410
  `event N is older than 7 days; reload`; an id above the newest answers
  400 `unknown event id N`; anything but a non-negative integer answers 400
  `after must be an event id`. `?task=N` keeps one task's events, and
  answers 404 `task not found` for a task the caller may not see.
  (`internal/events/stream.go`, `startAt`)
- Each event is `id: <id>`, `event: <type>` and one `data:` line holding
  `{id, at, type, task_number | workspace_id, data}`. A stream opened
  without `Last-Event-ID` or `after` first sends `id: <start>` alone, a
  block without data that no client dispatches as an event, so a client
  the server disconnects before any event resumes from where it started
  (EventSource takes it as its last event id; `outpost events` and the
  test client do the same). An idle stream sends
  `: keepalive` every 15 s (`events.KeepaliveEvery`). (`stream.go`)
- A slow stream is measured only once it has caught up with its replay: a
  stream replaying a long backlog is not "behind". After that, a stream
  more than 1000 events behind (`events.MaxBehind`) the events it would
  send is ended; the client reconnects with its `Last-Event-ID`. The
  watcher looks every 100 ms. This is the declared deviation
  `slow-stream-measured-after-replay`. (`stream.go`, `watch`)
- A stream's cursor passes every event it has read, sent or not: a
  `?task` stream or a member who may see few events reads each row once,
  and the slow-client watcher counts only the events the stream owes.
  (`stream.go`; `visibility.go`, `visibleWhere`)
- A prune between reading the start id and the first read could delete
  events the client is owed; the stream checks `pruned_through` again
  after its first read and, when it passed the start id, ends before
  sending anything, so the reconnection is answered 410. A read that fails
  ends the stream and is logged. (`stream.go`)
- `Server.Shutdown` closes its own handler's open streams;
  `events.CloseStreams()` closes every handler's, which the tests use to
  end a stream from the server's side. `outpost serve` stops through
  apikit's own SIGTERM handler instead, which stops the listener; `Start`
  returns at once and the process exits, ending open streams with it, so
  no stream holds the shutdown. (`stream.go`;
  `internal/server/server.go`; `cmd/outpost/e2e_test.go`,
  `TestE2E_ServeEndsOpenStreamsWhenItStops`)

## MCP

- `POST /api/v1/mcp` speaks JSON-RPC 2.0 over Streamable HTTP without
  sessions: `initialize` answers protocol version `2025-06-18` and the
  binary's version from its build information (`dev` without one);
  `tools/list` and `tools/call`; a notification answers 202. `GET` and
  `DELETE` answer 405 with `Allow: POST`. Errors: -32700 for a body that
  is not JSON, -32600 for a request that is not JSON-RPC 2.0, -32601 for
  an unknown method, -32602 for unknown tools and bad arguments
  (`missing argument X`, `argument X must be an integer`, …).
  (`internal/mcp/mcp.go`, `registry.go`)
- A tool call is an API request: the tool's method and path, its
  arguments as path parameters, query or body, sent through the API's own
  router with the caller's credential, so every permission check and
  every session-token limit applies unchanged. The answer's body is the
  tool result's text; an API error is a result with `isError: true` and
  the API's message. (`mcp.go`)
- The nine tools: `list_workspaces`, `get_workspace`, `create_task`,
  `list_tasks`, `get_task`, `read_transcript`, `send_message`,
  `withdraw_message`, `archive_task`. `get_workspace` takes `ref`, a
  workspace's id or name; `withdraw_message`'s `id` is a string, the
  message's id. The registry refuses a tool whose path has a
  `decisions` segment (`decisions are answered by people, not through
  MCP`) and a second tool of a name. (`internal/mcp/tools.go`,
  `registry.go`)

## Session tokens

- Every start of a session (create, restart, retry) first revokes every
  earlier token of the task, then issues a personal access token of the
  task's owner named `session task <n>` with `team:read`, `tasks:read` and
  `tasks:drive`, valid 24 h, recorded in `outpost_session_tokens`. The
  `pats` row and the record are written in one transaction.
  (`internal/sessions/tokens.go`, `Issue`; `internal/tasks/runner.go`,
  `startSession`)
- The token is written as the agent's user (uid 1000) to
  `/outpost/home/.outpost/token` with mode 0600, and the helper
  `/outpost/home/.outpost/headers.sh` (0700) prints `{"Authorization":
  "Bearer <token>"}` from it, so a renewed token is read at every call.
  Claude Code gets `--mcp-config` naming `<session URL>/api/v1/mcp` and the
  helper, on resume too. Codex gets `[mcp_servers.outpost]` in
  `config.toml` with `bearer_token_env_var = "OUTPOST_TOKEN"`, and every
  turn runs behind `sh -c` exporting `OUTPOST_TOKEN` from the file.
  (`tokens.go`, `Install`; `internal/agent/claude.go`, `codex.go`)
- `Issue` and `RevokeSession` take the `*sql.DB` the runner holds, not
  apikit's wrapper. (`tokens.go`)
- Issue, renewal and revocation of one task's tokens are serialized by a
  per-task lock of package `sessions`, not by the runner's task lock,
  which package `sessions` cannot reach without an import cycle. `Renew`
  checks under that lock that the session still runs, so a revocation at
  the session's end always follows any renewal. This is the declared
  deviation `session-token-lock`. (`tokens.go`, `lock`; `renew.go`)
- Root middleware limits a session token, decided on the credential apikit
  validates (never on the header's form), to its task's routes
  (`/api/v1/tasks/:n` and below), `GET /workspaces` and
  `/workspaces/:ref`, `GET /events?task=<its task>` and `/mcp`; anything
  else, apikit's own routes included, answers 403 `this token is limited
  to task <n>`. (`internal/sessions/limit.go`)
- The renewer runs every 10 minutes (`sessions.RenewEvery`) and, for every
  running session whose newest unrevoked token has less than 2 h left
  (`sessions.RenewBefore`), issues a new token and writes it over the
  file. A token whose write fails is revoked again, so the next pass
  renews. Archive, a start that fails and retry revoke the session's
  tokens; archive revokes once more after the task's start has ended,
  since a start that was issuing its token when the archive revoked would
  otherwise leave that token valid.
  (`internal/sessions/renew.go`; `internal/tasks/archive.go`,
  `limits.go`)
- The session URL is `--session-url`, else `OUTPOST_SESSION_URL`, else
  `http://host.containers.internal:<port>` on the port the server bound; a
  session that starts before the listener has bound waits for it, up to
  10 s. (`internal/sessions/url.go`; `internal/server/server.go`,
  `sessionURLOf`)

## The CLI

- `outpost events [--after <id>] [--task <n>]` reads the stream with a
  plain HTTP client without a timeout, since apikit's client has no
  streaming call; it trusts the CA file of `--ca-file`, else
  `AK_CA_FILE` (`config.toml`'s `ca_file` is not read). When the server
  ends the stream it reconnects after 1 s with `Last-Event-ID` of the last
  event printed, or, before any, of the stream's start. A refused stream prints the API's error envelope and
  exits 1; a stream that cannot be reached at all exits 2.
  (`internal/cli/events.go`)
- The binary runs every command under a context that SIGINT and SIGTERM
  cancel, so `outpost events` exits 0 when interrupted. `outpost serve`
  keeps apikit's own signal handling. (`cmd/outpost/main.go`)

## Test support

- `servertest.NewSessions` builds a server with the local engine and the
  fake agent installed, shared by the events and sessions tests.
  (`internal/servertest/sessions.go`)
- The fake agent's prompt `mcp T ARGS` calls the configured MCP server and
  records each call (`agenttest.MCPCall`) in `$HOME/fakeagent.json`.
  (`internal/agent/agenttest`)
- The local engine keeps its volumes as `<root>/<name>` with
  `enginetest.WithVolumeRoot`, which the e2e binary takes from
  `OUTPOST_LOCAL_VOLUME_ROOT`, so a test can read a task's home by the
  volume's name. (`internal/engine/enginetest/local.go`,
  `cmd/outpost/engine_local.go`)
- A test that sets a session URL avoids the string `/outpost` in it: the
  local engine rewrites that prefix in every argument to the volume's
  directory. (`internal/sessions/tokens_test.go`)
- The real-agent test runs Claude Code against the server's MCP endpoint
  only with `ANTHROPIC_API_KEY` set and `claude` on `PATH`, and is skipped
  otherwise. (`internal/sessions/realagent_test.go`)

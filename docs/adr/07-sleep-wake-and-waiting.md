# Sleep, wake and waiting: decisions the code follows

Package `07_sleep_wake_and_waiting`. Each entry is a rule the code follows
where the specification said something else or nothing, with where it lives.

## Sleeping and waking

- A client action is a person's request to `/tasks/:n` of their own task.
  A request made with a session token is not one: `sessions.Limit` marks
  it, and `sessions.TaskOf` reads the mark. The `/tasks` group's `touch`
  middleware stamps `last_client_at`. Of the event streams, only a
  person's stream holds the task awake. (`internal/tasks/sleep.go`)
- `last_turn_end_at` is stamped whenever the runner moves a task to idle.
  The sleep check runs every `SleepCheckEvery` (1 minute) and applies the
  rule lowest number first. (`sleep.go`, `RunSleepCheck`)
- The wake reason is stored in `outpost_tasks.woken_by`. The start that
  follows appends `woken by <reason>` after `.agents/resume`, so a wake
  still queued when the server restarts keeps its reason.
  (`internal/tasks/runner.go`, `startSession`)
- A sleeping task's `container_id` is cleared. `sessions.Renew` already
  renews only tasks with a running container, so it needed no change.
- `RerunSetup` counts its script as running from the request on, so a
  sleep check cannot slip in before its goroutine starts the script.
- `Options.IdleScale` multiplies the idle timeout, the 15 minutes without
  a client and the 60 minutes of a CI wait. The end-to-end binary reads it,
  and the loop periods, from `OUTPOST_IDLE_SCALE`,
  `OUTPOST_SLEEP_CHECK_EVERY`, `OUTPOST_CHECKIN_TICK` and
  `OUTPOST_CI_POLL_EVERY`. Only the `e2e_local` build reads them.
  (`cmd/outpost/engine_local.go`)

## Check-ins

- A check-in is sent before its next time is written. A server that stops
  between the two delivers it again at its next start, and never loses it.
  (`internal/tasks/checkins.go`, `RunCheckins`)
- DELETE of a check-in that is already done or cancelled answers 204 and
  leaves its state as it is.
- The MCP tools take `in_minutes`, `every_minutes` and `cancel_checkin`'s
  `id` as integers. The test matching tools to their routes takes them so.

## CI waits

- A hub that does not answer during a poll leaves the wait for the next
  poll, and the 60 minutes still end it. A wait whose ref was deleted
  keeps reading its commit's CI. (`internal/tasks/ciwait.go`)
- An archived task's waits are never polled into a message. POST on an
  archived task answers 409 `task is archived`.
- On Parley the ref is read in the task's fork, `<workspace>--t<n>`, and
  the checks are those of the change whose source workspace is that fork.
  (`internal/hub/parley.go`)

## Services, previews and the terminal

- Every task container joins one network, `outpost` by default
  (`--task-network`). The server reaches a service through
  `Engine.Address`, the container's address on that network.
  `compose.yaml` puts the server on the same network. On Podman the network
  is created when missing. When a container has several networks,
  `Address` reads the address on that network by name.
  (`internal/engine/podman.go`)
- A start waits up to 5 s (`ServiceReadyWait`) for the declared ports, so
  each service listens before the agent's first message.
  (`internal/tasks/services.go`)
- Tickets (previews and terminals) are stored as the hex SHA-256 of 32
  random bytes. A ticket is valid up to and including its `expires_at`.
  (`internal/tasks/tickets.go`)
- A proxied request loses its `Authorization` and `Cookie` headers.
  (`internal/tasks/preview.go`)
- The terminal socket also wakes a task that fell asleep after its ticket
  was minted. The shell starts before the WebSocket is accepted, so a 502
  is still an HTTP answer. (`internal/tasks/terminal.go`)
- On the local engine, an exec on a terminal leads its own session. Its
  Stdin `Close` leaves the terminal open, and its output ends when the
  terminal does. (`internal/engine/enginetest/local.go`)
- `outpost tasks terminal`'s test drives the command against a fake
  terminal server in the test, so it sees the frames the command sends.
  (`internal/cli/tasks_wait_test.go`)
- The fake agent doubles as `fakeweb`, a web service for the tests. It
  records, for each message, which declared ports accepted a connection.
  (`internal/agent/agenttest`)

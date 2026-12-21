# Requests, decisions and notifications: decisions the code follows

Package `08_requests_decisions_and_notifications`. Each entry is a rule the
code follows where the specification said something else or nothing, with
where it lives.

## Requests and decisions

- Requests and decisions are rows of one table, `outpost_asks` (`type`
  request or decision). The `internal/asks` package holds the store, and
  `internal/decisions` builds on it. Archiving a task cancels its open asks
  through `tasks.OnArchive`, in the archive's own transaction.
  (`internal/asks/asks.go`, `cancelOpen`)
- `asks.CreateRequest` reads whether the task is archived in the
  transaction that stores the request: an archive cannot slip in between.
  Once the request is stored, a transcript notice that cannot be appended
  is logged, and the request is still answered 201, so a retry does not
  ask twice. (`internal/asks/requests.go`)
- In this package only a task's owner may answer for it, so a request to
  anyone else is redirected to the owner. Package 10's sharing is what
  widens who may answer. (`internal/asks/requests.go`, `ask`)
- `decisions.Create` checks membership against the server's one team
  (`outpost_team`). Callers then need no team id.
  (`internal/decisions/decisions.go`, `isMember`)
- An approval of an item is held to the approval's rules: "approval needs
  the member who approves" and "approver is not a member". The item
  decision's messages apply to the other kinds of item decision.
  (`decisions.go`, `checkAddressee`)
- The answer to a decision runs its handler once, after the commit, with a
  context that outlives the request. A handler's error is logged and the
  answer stands. No timer exists in `internal/decisions`, and a test keeps
  it so. (`internal/decisions/routes.go`, `answer`)
- `decisions.Create`, `decisions.OnAnswer` and `asks.RegisterInboxSection`
  have no production caller yet. They are the extension points that later
  packages (the item engine) call.

## Status and the inbox

- A task view's `status` comes from the hook `tasks.SetStatus`, which
  `internal/asks` registers. Without a hook the view has no status. The task
  list reads all its rows before building views, because a status reads the
  database too. (`internal/tasks/hooks.go`, `internal/tasks/tasks.go`)
- `GET /me/inbox` is mounted outside the `/me` group, whose routes need
  `me:manage`. The inbox needs membership, a person's credential and
  `tasks:read`. (`internal/asks/requests.go`, `Register`)
- `decisions.Create` does not refuse an archived task, because its rules
  say nothing of one. Neither inbox list holds the asks of an archived
  task. (`internal/asks/inbox.go`)
- A failing inbox section answers 500 `inbox section <name> failed`, and
  the error goes to the log. (`internal/asks/inbox.go`)

## Notifications

- A notification event needs `tasks:read` on the stream, whatever its
  type: a credential without it gets none. Most types carry a task's or a
  decision's text (a request's question, a decision's title and body, an
  answer, a check-in's note, a mention's excerpt), all read elsewhere
  under `tasks:read`; the workspace types are held to the same rule, so
  that no type, nor a later one, leaks. The spec said only that a
  notification is an event on the member's own stream. (`notify.go`,
  `init`; `internal/events/stream.go`, `RequireTasksRead`)
- Notifications follow the server's clock: `internal/clock` carries
  `Options.Now` in each request's context (through the runner's middleware)
  and in the loops' contexts.
- `PATCH /me/notifications` reads and writes the settings in one
  transaction, so two changes made at once both stand.
- `PATCH /me/notifications` with `webhook: {url}` and no `types` gives a new
  webhook every type and keeps a stored webhook's types. The same url keeps
  the stored secret, and only a new url makes a new one.
  (`internal/notify/settings.go`, `applyWebhook`)
- A delivery reads the member's webhook when it is attempted, not when it is
  queued. If the webhook was removed meanwhile, the attempt fails with the
  reason `the webhook was removed` and follows the retry schedule. Its
  last line reads `notification <id> to (no webhook) failed: the webhook
  was removed`.
  (`internal/notify/worker.go`, `post`)
- Command deliveries are queued for every workspace_red, workspace_held and
  decision event. A server started without a notify command deletes them
  at its next tick and runs nothing. (`worker.go`, `attempt`)
- Due deliveries run side by side, each in its own goroutine. A delivery is
  never attempted twice at once, and a tick never waits for an attempt. The
  notify command can therefore receive events out of order. Before an
  attempt, the worker reads the delivery again: one that another round
  has delivered, or failed and put off, is not attempted.
  (`worker.go`, `launch`, `stillDue`)
- An attempt that cannot be made (the secret does not open, a row cannot
  be read) is a failed attempt, its error the reason, and it follows the
  retry schedule. `Stop` interrupts the attempts under way (the command's
  process group is killed). It does not count them, so they are made
  again at the next start. (`worker.go`, `attempt`, `Stop`)
- The command runs in its own process group, and at 30 s the whole group is
  killed, so `sh -c 'sleep 60'` cannot outlive its timeout.
  (`worker.go`, `run`)
- A check-in's failure is told when the turn of a message whose source is
  `checkin` ends with `is_error`. The runner records which message's turn
  the agent is taking: it sets the record before handing the message over,
  and clears it at the turn's result or when the agent starts a turn on its
  own (the task moving from idle). `outpost_messages.source` records each
  message's source. (`internal/tasks/runner.go`, `setTurn`, `resultOf`)
- The delivery timeouts are the spec's real 10 s and 30 s, and the notify
  package's tests wait them out: the package takes about a minute on its
  own.

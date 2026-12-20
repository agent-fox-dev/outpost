# Sharing, driving and take-over: decisions the code follows

Package `10_sharing_driving_and_take_over`. Each entry is a rule the code
follows where the specification said something else or nothing, with
where it lives.

## Roles

- A member's standing on a task is the type `tasks.MemberRole` (none,
  watcher, driver, owner, in that order), answered by the function
  `tasks.Role`. Go does not let a type and a function share a name.
  (`internal/tasks/access.go`)
- `h.read` and `h.drive` check the token's scope (`tasks:read`,
  `tasks:drive`); each handler asks for its role level through
  `Handlers.taskAt(c, level)`, which answers 404 with no role and the
  403s below the level. `noSession` refuses the task's session token on
  the routes the spec closes to it. (`internal/tasks/tasks.go`,
  `access.go`)
- A preview or terminal ticket is honoured while its member has the
  route's role on the task: watcher for a preview, driver for the
  terminal. A member who loses the role loses the URL with it.
  (`internal/tasks/preview.go`, `terminal.go`)
- A Watcher's preview request neither holds the task awake nor wakes it
  (decision 11 of the spec: a Watcher's requests do not keep a task
  awake); while the task sleeps or is held it answers 502 `preview
  unreachable: task is not awake`. (`Handlers.servePreview`)
- Resume asks for a role on the task (watcher and up) and then the
  holder, the owner or a Driver: a holder whose grant was taken away
  after the take-over is answered 404 like anyone with no role, and the
  owner or a Driver resumes. (`Handlers.resume`, `internal/tasks/takeover.go`)

## Turns on the Driver's account

- `agent.Run.SetCredential(kind, credential)` takes the account's kind
  with its credential: codex chooses between its environment and
  `auth.json` by kind. Claude's is a no-op, because the runner starts a
  claude session again with `--resume` when the turn's account changes.
  (`internal/agent/agent.go`, `codex.go`, `claude.go`,
  `Runner.agentFor` in `internal/tasks/runner.go`)
- A Driver's message whose account went away before delivery runs on the
  owner's account. (`Runner.turnAccount`, `internal/tasks/drive.go`)
- The reason a request's answer wakes a task is `an answer`, so the
  transcript notes `woken by an answer`; a Driver may answer a request or
  decision addressed to the owner. (`internal/asks/requests.go`,
  `tasks.AnswersFor`, `internal/decisions/routes.go`)

## Notes, comments and the diff

- Messages carry an `ahead` rank: notes 2, the first session's prompt 1,
  everything else 0. The queue is delivered `ORDER BY ahead DESC,
  created_at`. When notes go before a first session's prompt, the prompt
  is queued as the owner's message (source `prompt`) behind them and
  marked sent. (`outpost_messages.ahead`, `internal/tasks/notes.go`)
- A note's subject ref is a task's number in JSON, an item's ref a
  string. (`internal/notes/notes.go`)
- A comment reaches the agent through `Runner.Send` as the message
  `Review comment on <path>:<line>: <text>`, source `comment`.
  (`internal/tasks/comments.go`)
- The diff's snapshot is taken when the task falls asleep (before its
  container goes), when it is archived, when it is taken over, and when
  a start fails after its prompt was sent. (`Runner.snapshotDiff`,
  `internal/tasks/diff.go`)

## Take-over and resume

- `asks.Status` takes the holder as a `tasks.UserRef`: `Waiting on
  <username>` names the holder, and `Needs you` compares the holder's id
  with the viewer's. (`internal/asks/status.go`)
- A queued or starting task whose prompt was sent is refused as `a turn
  is running; stop it first`, one whose prompt was not as `task has no
  repository yet`. The take-over notes `taken over by <username>` in the
  transcript. (`internal/tasks/takeover.go`)
- An asleep task is taken over through a short-lived container of its
  image on its volume, named `<container>-takeover`. The remote is the
  fork on Parley, else the clone URL. (`Runner.Takeover`, `remoteOf`)
- A resumed session fetches the branch and resets to it (`git reset
  --hard FETCH_HEAD`, `git clean -fd`) before the session's secrets are
  read. (`Runner.resumeBranch`, called from `startSession`)

## Mentions

- The tasks package calls the hook `tasks.OnText` once for each message,
  note and comment a person writes, in the transaction that stores it.
  It is not called for a comment's message or Outpost's own.
  (`internal/tasks/hooks.go`)
- `mentions.Handlers.Register` takes the API group and mounts `DELETE
  /me/mentions/:id` beside `GET /me/inbox`. It requires a member, a
  person and `tasks:read`, because the `/me` group's routes need
  `me:manage`. (`internal/mentions/mentions.go`,
  `internal/server/server.go`)
- Inbox sections are given no database, so the mentions section reads
  the runner's through `tasks.DB(ctx)`. (`internal/tasks/hooks.go`)
- A yes to `Grant <username> watch access to task <n>?` grants watcher
  through `tasks.GrantWatch`, which leaves a grant already held as it is;
  the answer sends the agent nothing. (`internal/tasks/access.go`)
- That request is answered by the owner alone. Decision 7 of the spec
  lets Drivers answer what is addressed to the owner, but a yes changes
  the task's grants, which only the owner does; `asks.AddresseeOnly`
  marks its source, and a Driver gets 403 `this request is addressed to
  <username>`. (`internal/asks/requests.go`, `internal/mentions`)

## The command line

- `tasks comment` splits `<path>:<line>` at its last colon; anything else
  exits 2 before any request. `tasks list --shared` prints the role
  after the list's usual line. (`internal/cli/share.go`, `tasks.go`)

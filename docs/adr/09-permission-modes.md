# Permission modes: decisions the code follows

Package `09_permission_modes`. Each entry is a rule the code follows where
the specification said something else or nothing, with where it lives.

## Modes and turns

- `PATCH /tasks/:n` takes `idle_timeout_m`, `mode`, or both. A body with
  neither still answers the idle timeout's 400. A value of
  `allowed_hosts` that is not a list is refused with `allowed_hosts must
  be a list of host names`, a message the spec does not name.
  (`internal/tasks/sleep.go`, `internal/workspaces/settings.go`)
- The turn counts in `startAgent`, at each message the runner gives, and
  when the agent starts a turn of its own. The turn's mode is the one it
  started with; before a task's first turn, the task's own mode applies.
  (`internal/guard/turn.go`, `Handlers.modeOf` in `internal/guard/guard.go`)

## Classifying calls

- `sh <file>` is not read: a script's push is left to the pre-push hook.
  (`internal/guard/classify.go`)
- The pre-push call (`git-pre-push`) is classified beside the other
  kinds, in `prePushRisky`. There is no `internal/guard/prepush.go`, and
  `outpost guard pre-push` lives in `internal/cli/guard.go`.

## The guard in the session

- `Runner.OnSessionStart` and `Runner.OnEnd` are methods of the runner,
  not package-level hooks. Each server's runner keeps its own installer
  and end handler, which parallel test servers need.
  (`internal/tasks/hooks.go`)
- servertest gives every server a stand-in guard script that allows
  everything; the guard's own tests set `GuardBinary` to
  `servertest.OutpostBinary(t)`. (`internal/servertest/servertest.go`)
- A hook wrapper reads `OUTPOST_PREV_HOOKS` from `session.env` when it
  runs, so the previous hooks are found inside a container and on the
  local engine alike. (`internal/guard/install.go`, `hooksScript`)
- The guard's own HTTP client ignores the session's proxy variables. It
  reaches the server directly, so a proxy that could not be bound does not
  cut the guard off. (`internal/cli/guard.go`, `newGuardClient`)
- `outpost guard pre-push` ends with the previous hook's exit status
  through `cli.ExitError`, which `main` maps to that code without
  printing. (`internal/cli/guard.go`, `cmd/outpost/main.go`)
- The guard result reaches the agent through the runner's session state,
  and the agent's `Session.Guard` adds `--settings` and
  `--setting-sources user` before the session's arguments.
  (`internal/tasks/runner.go`, `internal/agent/claude.go`)

## The reviewer and the owner

- The transcript's `kind` check now admits `guard`. An older database's
  transcript table is rebuilt once at start, because SQLite cannot change
  a table's check in place. (`internal/store/schema.go`,
  `allowGuardEvents`)
- `asks.RegisterAnswerHandler(prefix, fn)` lets the guard take the
  answers to its own requests (source `guard:<action id>`): no message is
  sent to the agent. `asks` does not import `guard`.
  (`internal/asks/requests.go`, `internal/guard/review.go`, `Answered`)
- The action keeps the reviewer's refusal in its `review` column. A no
  after a refusal reads `refused by the reviewer: <reason>; refused by
  <username>`; after no verdict, a timeout or no reviewer it reads
  `refused by <username>`. (`internal/guard/review.go`)
- An action whose owner cannot be asked (the task was archived meanwhile)
  is refused with `the task ended`. (`Reviewer.askOwner`)
- The fake agent stands in for the reviewer when called as `claude -p
  --output-format json`. It answers from `$HOME/.fake-reviewer`, and a
  hanging reviewer writes its pid so a test can see it killed.
  (`internal/agent/agenttest/fakeagent/main.go`)
- `internal/guard/testdata/claude-print.json` is written by hand in the
  documented shape of `claude -p --output-format json`, not captured. A
  capture would spend a person's Claude credential, which the repository's
  tests and tools never use. The README beside it gives the capture
  command. (Deviation D1)

## The egress proxy

- The proxy URL's host is the session URL's host and its port the bound
  port. When the bind failed it is the configured port, so the sessions'
  programs reach nothing rather than something unchecked.
  (`internal/server/server.go`, `startGuard`)
- A request still held 5 seconds past the review's timeout gets a 403
  with no request id. The review always records an outcome before that.
  (`internal/guard/proxy.go`, `reviewSlack`)
- servertest servers and the outpost binary's test servers bind the proxy
  to `127.0.0.1:0`. (`internal/servertest/servertest.go`,
  `cmd/outpost/serve_test.go`)

## The CLI

- `outpost tasks set` already existed for `--idle-timeout`; it gains
  `--mode` rather than a second command, and still refuses to run with no
  flag. With other flags beside `--allowed-hosts`, `outpost workspaces
  set` prints the workspace as before. (`internal/cli/tasks_wait.go`,
  `internal/cli/workspaces.go`)

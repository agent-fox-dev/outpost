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

- `sh <file>` is not read: a script's push is left to the pre-push hook
  and to the egress proxy. A script that passes `--no-verify` skips the
  hook, so a push that reaches a host the proxy intercepts (a bound host
  of `20_credential_proxy`, the only place the container's provider
  credentials work) is checked again there, ref by ref, from the command
  list of its `git-receive-pack` request. The session's branch passes.
  Any other ref passes only on an allowed pre-push check, or a push the
  proxy held, of that ref and object to that host, which it uses up;
  otherwise the push is held as a push action (tool `git-receive-pack`,
  summary `push to <refs> on <host>`), as the pre-push call is, and
  answered 403 with `outpost: push to <refs> is not allowed for task
  <n>…` unless it is allowed in time. A command list that cannot be read
  (a signed push, an encoding other than gzip) is held as `push to an
  unreadable destination`. A refused push ends the connection before its
  pack is read. The proxy reads refs, not which repository a push goes
  to, and sees no push over a tunnelled host (SSH, a host no credential
  is bound to) and no write through a hub's API; the hub's own branch
  protection is the check for those. (`internal/intercept/push.go`,
  `Proxy.CheckPush` in `internal/guard/proxy.go`; issue #16)
- The pre-push check consumes an allowed `git push` of the turn only when
  that push named each ref the check pushes, other than the session's
  branch, on the same remote. A push whose destinations cannot be read
  from its arguments (`--all`, `--mirror`, `--tags`, `--follow-tags`,
  `--prune`, no refspec, `HEAD` alone) names any. The check is then
  stored allowed, by whoever allowed the push, so that the proxy lets
  through the push it checked. (`Handlers.consume` in
  `internal/guard/guard.go`, `Action.Dests` in
  `internal/guard/classify.go`; issue #16)
- A Bash call's relative paths are read from the directory its `cd`s
  lead to, from the repository on. A `cd` to a directory that is not a
  literal (or `cd -`) makes every later relative write a write outside,
  and so does a path argument or redirection that is not a literal. The
  agent can write its own home, `~/.outpost/bin` included, so a write
  there must not pass unread. (`classifier.cd`, `classifier.write`)
- `git remote add`, `set-url`, `rename`, `remove`, `set-head` and
  `set-branches` count as pushes, as `git config` writes do: a changed
  `origin` would make a push of the task's own branch pass both checks.
  (decision 8, `remoteWrites`)
- The pre-push call (`git-pre-push`) is classified beside the other
  kinds, in `prePushRisky`. There is no `internal/guard/prepush.go`, and
  `outpost guard pre-push` lives in `internal/cli/guard.go`.

## The guard in the session

- `Runner.OnSessionStart` and `Runner.OnEnd` are methods of the runner,
  not package-level hooks. Each server's runner keeps its own installer
  and end handler, which parallel test servers need. The end handler
  runs when a task is archived or its start fails ("the task ended") and
  when it falls asleep ("the session ended"), before the session's token
  is revoked. It also runs ("the session ended") when the agent's run
  ends on its own, since the hooks it held died with it.
  (`internal/tasks/hooks.go`, `archive.go`, `runner.go`, `sleep.go`)
- The hook command is `…/outpost guard || { echo "outpost: the guard
  could not run" >&2; exit 2; }`, not the bare `…/outpost guard` the
  spec's check names. Claude Code treats a hook's exit code other than 2
  as a non-blocking error and runs the call, so a guard binary that
  cannot run (a missing file, another architecture: exit 126 or 127)
  would let every call through unchecked. Exit 2 denies it.
  (`internal/guard/install.go`, `HookCommand`; Deviation D2)
- At each session's start the installer reads both the hash file and the
  installed binary's own SHA-256 (`sha256sum`, else `shasum -a 256`), and
  copies the binary again unless both are the server's. The agent can
  write its home, so the hash file alone does not say the binary is
  still Outpost's. (`Installer.Install`)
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
- The reviewer runs with `HOME=/outpost/home`, as the spec's check says,
  and with `CLAUDE_CONFIG_DIR` set to an empty directory of its own,
  `~/.outpost/review-config/<action id>`, removed when it ends. With
  `--setting-sources user` alone, Claude Code would otherwise load the
  agent-writable `~/.claude/settings.json` and `~/.claude/CLAUDE.md`,
  and decision 9 says nothing the agent wrote reaches the reviewer.
  (`Reviewer.review`)
- Reviews of one task can run at once (a held tool call and held proxy
  requests). They share the review directory, which is emptied only when
  no other review runs in the container. (`Reviewer.prepare`)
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
- Every proxy action's upstream is dialled through `DialUpstream`,
  which refuses loopback, link-local and unspecified addresses after the
  name resolves, in either mode. The proxy runs on the server's host, so
  without this a task could reach the server's own local services or the
  cloud metadata endpoint, which its container would not reach. Tests
  replace the dialer through `Options.EgressDial`.
  (`internal/guard/proxy.go`)
- Tasks stored before the proxy existed get a proxy secret of their own
  at the next start: the migration gives every empty `proxy_secret` a
  random one, without which all their proxied traffic would get 407.
  (`internal/store/schema.go`, `giveProxySecrets`)
- servertest servers and the outpost binary's test servers bind the proxy
  to `127.0.0.1:0`. (`internal/servertest/servertest.go`,
  `cmd/outpost/serve_test.go`)

## The CLI

- `outpost tasks set` already existed for `--idle-timeout`; it gains
  `--mode` rather than a second command, and still refuses to run with no
  flag. With other flags beside `--allowed-hosts`, `outpost workspaces
  set` prints the workspace as before. (`internal/cli/tasks_wait.go`,
  `internal/cli/workspaces.go`)

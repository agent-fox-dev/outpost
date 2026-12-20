# Task sessions: decisions the code follows

Package `05_task_sessions`. Each entry is a rule the code follows where
the specification said something else or nothing, with where it lives.

## The engine

- `engine.Proc` is an interface (`Stdin`, `Stdout`, `Stderr`, `Wait`,
  `Kill`). The caller reads `Stdout` and `Stderr` to their end; an exec
  whose output nobody reads may block on writing it. `Wait` answers 128 plus
  the signal's number for an exec a signal ended, as a container engine
  does (137 after `Kill`). `Exec`'s context bounds starting the exec, not
  the exec. (`internal/engine/engine.go`)
- Podman: `EnsureVolume` asks `GET /volumes/{name}/exists` and creates the
  volume on 404; a 409 on the create (made meanwhile) is "exists". `Stop`
  passes `timeout=2`, since the container's `sleep infinity` as PID 1
  ignores the polite signal. `Remove` answers a 404 as success. A container
  that does not start is removed. (`internal/engine/podman.go`)
- Podman exec streams: the exec start is sent on a connection of its own
  with `Connection: Upgrade` and `Upgrade: tcp`; after `101` the
  connection carries standard input up and the multiplexed frames down.
  Closing `Stdin` closes the connection's writing half, which the engine
  passes on as the end of input. (`internal/engine/podman.go`)
- The pid Podman's exec inspect reports is the host's, which names no
  process in the container's pid namespace. Every Podman exec therefore
  runs behind `sh -c '{ echo $$ > "$0"; } 2>/dev/null; exec "$@"'
  /tmp/.outpost-exec-<uuid> <command>`: the shell writes its own pid, as
  the container sees it, to a file of the exec's own and execs the
  command in its place, keeping that pid. `Kill`'s root exec reads the
  file, checks that it holds a number, kills that process group (the
  process alone when the group is gone), and removes the file; a kill that
  fails for an exec that no longer runs is no error. The file is in
  `/tmp`, where the exec's own user could rewrite it and so have `Kill`
  end another process of the same container; the container is the task's
  alone, so nothing outside it can be reached that way. A killed child
  stays a zombie until the container is removed: the container's first
  process, `sleep infinity`, reaps nothing. (`internal/engine/podman.go`;
  `internal/engine/podman_integration_test.go`,
  `TestPodman_ExecKillEndsTheExecAndItsChildren`)
- A fraction of a processor is rounded to the nearest microsecond of CPU
  quota per 100000 µs period (0.29 is 29000, not 28999).
  (`internal/engine/podman.go`, `resourceLimits`)
- Podman execs are not run under `setsid`, as step 1.3 of the task list
  says: the engine starts each exec's process as the leader of its own
  session and process group (pid = pgid = sid), so killing that group
  reaches all it started, and busybox's `setsid` forks when its caller
  already leads a group, so the exec's process ended at once with exit 0
  and no output, and the attached streams with it. Found by the real
  Podman smoke test. (`internal/engine/podman.go`)
- `enginetest.Local` runs every exec as the test's user: `ExecSpec.User`
  is recorded, not applied, and each `sh -c` script is prefixed with
  `chown() { :; }; `, so that the start's root preparation
  `[ "$(stat -c %u:%g /outpost)" = 1000:1000 ] || chown 1000:1000 /outpost`
  succeeds on a host whose `stat` has no `-c` and whose user cannot give
  files away. (`internal/engine/enginetest/local.go`)
- `enginetest.Local` builds an exec's PATH as the `PathDirs`, then the
  spec's PATH, then the host's, and looks the command up on that PATH, not
  the test process's, so a fake agent on `PathDirs` wins over an installed
  CLI. Recorded execs keep the spec's `Env` as given.
  (`internal/engine/enginetest/local.go`)
- `enginetest.Local.Start` refuses the name of a container that is not
  removed; `Containers()` keeps removed containers, marked `Removed`.
  `PathDirs` adds to the directories given before. The e2e binary reads
  `OUTPOST_LOCAL_ENGINE_PATH` into `PathDirs`. (`cmd/outpost/engine_local.go`)

## The agent drivers

- Claude Code 2.1 writes lines the mapping does not name on every run:
  `system` lines of subtypes other than `init` (`hook_started`,
  `hook_response`, `thinking_tokens`, …), `rate_limit_event` and, with
  partial messages, `stream_event`; and `thinking` blocks in assistant
  messages. They carry no work, so the claude driver stores none of them,
  rather than a notice for each. A `user` line whose content is text, not
  tool results, makes nothing either: the runner records people's messages
  itself. Any other type, and a line that is not JSON, is a notice holding
  the line. (`internal/agent/claude.go`, `mapLine`)
- Codex writes an `error` line for each retry of a turn that may still
  succeed (`Reconnecting... 2/5`), and `turn.failed` when it does not. An
  `error` line is therefore a notice of its message, not a result; only
  `turn.completed` and `turn.failed` end a turn. (`internal/agent/codex.go`,
  `mapLine`)
- A Codex exec that ends without `turn.completed` or `turn.failed` (and not
  by `Close`) writes the notice `the agent exited without a result: exit
  code <n>` with its last 20 lines of standard error, then a result
  `{is_error: true, subtype: error}`, so that the turn ends. A Claude Code
  process that ends during a turn writes the same notice and no result:
  the end of its process (`Run.Wait`) ends the run.
  (`internal/agent/codex.go`, `internal/agent/claude.go`)
- An API key reaches Codex in both `OPENAI_API_KEY` and `CODEX_API_KEY`:
  codex-cli 0.179.0's `exec` reads `CODEX_API_KEY` and answers "Not logged
  in" with `OPENAI_API_KEY` alone. Both are Outpost's variables, so a
  secret of either name is left out. A subscription's `auth.json` is
  written by the codex driver's `Start`, through an exec as 1000:1000 that
  reads the credential on its standard input (`umask 077`, then
  `chmod 600`), so it is in no command line or environment.
  (`internal/agent/codex.go`)
- The codex message is passed after `--`, so a message that starts with
  `-` is not read as a flag, and the exec's standard input is closed at
  once: `codex exec` appends piped input to the prompt and waits for its
  end. (`internal/agent/codex.go`, `Turn`)
- The session id travels on every event (`Event.SessionID`): the line's
  own `session_id` for Claude Code, else the run's, which is the
  `--session-id` uuid the driver chose, the `--resume` id, or the
  `system` `init` line's; for Codex, the `thread.started` id from that line
  on. No event exists only to carry it. (`internal/agent`)
- A tool call is `{name, input}` and its result `{tool_use_id, output}`,
  exactly the contract's fields; the driver does not cut the output, the
  runner stores its first 65536 bytes. (`internal/agent`)
- `Send` with no turn running starts one, for both agents; `Turn` during a
  turn answers `agent.ErrBusy`; either answers `agent.ErrClosed` once the
  run has ended. A Codex `Turn` taken as the last turn's result arrives
  waits for that turn's exec to end before starting the next; an exec
  that still runs 30 s after its result is killed, and a `Turn` whose
  last exec has not ended 30 s after that fails, so that no `Turn`, which
  the runner calls under the task's lock, waits without end.
  (`internal/agent/codex.go`, `awaitLast`)

## Test support

- `internal/agent/testdata/codex.jsonl` is written by hand from Codex's
  documented `exec --json` shapes: no OpenAI account was available to
  capture a turn. The shapes of `thread.started`, `turn.started`, `error`,
  an `error` item and `turn.failed` were confirmed against codex-cli
  0.179.0 run with an invalid key. `claude-2.1.jsonl` is a real capture.
  (`internal/agent/testdata/README.md`)
- The fake agent is built once per test process, into a directory of the
  system's temporary directory named after a hash of its source, the Go
  version and `GOFLAGS`; later processes reuse it until the source
  changes, so a gate pays for the build once.
  (`internal/agent/agenttest/agenttest.go`)
- The fake agent refuses `--session-id` of a session it started before and
  `--resume` (or `exec resume`) of one it never started, as the real CLIs
  do. (`internal/agent/agenttest/fakeagent/main.go`)

## Creating and starting tasks

- `internal/tasks` finds a task's workspace through
  `workspaces.ForSession(ctx, db, vault, ref)`, which answers the workspace
  by id, else by name, with its hub spec and the credential opened, and
  404 "workspace not found" for neither. (`internal/workspaces/session.go`)
- The create checks the body in the contract's order and writes nothing
  before every check passed. Beyond the contract: an absent `workspace`
  answers 404 "workspace not found"; a `base_branch` that is not a string,
  or blank, answers 400 "base_branch must be a branch name"; a hub that
  answers the base-branch question with an error status (not unreachable)
  answers 502 with the hub's error. A prompt with no line that is not blank
  gives the title "Task <number>". (`internal/tasks/tasks.go`)
- `Hub.HasBranch` on Parley reads the workspace (for its clone URL) unless
  `Reachable` did, then lists the branch with `git ls-remote` on the clone
  URL with the workspace's credential; an unreachable error names the hub
  URL. On GitHub it reads `GET /repos/{o}/{r}/branches/{b}` (404 is false),
  on plain Git `git ls-remote refs/heads/<b>`. `FollowsOrigin` on GitHub
  and Git is built on it. (`internal/hub`)
- `Hub.CreateFork(ctx, name)` posts `{name}` to Parley's
  `POST /api/v1/workspaces/{slug}/forks` and answers the fork's `hub_url`,
  its clone URL. A 409 is taken as "the fork exists" (unverified against
  Parley) and the fork `GET /api/v1/workspaces/<slug>--<name>` is read for
  its `hub_url`. GitHub and Git answer `hub.ErrNoForks`. The fake Parley's
  forks route makes the fork a bare clone of the parent's repository.
  (`internal/hub/parley.go`, `internal/testutil/fakeparley/fakeparley.go`)
- `outpost_tasks` holds a `prompt` column beside those the plan lists: a
  start that has not sent the prompt (the first, or one after a failed
  start) needs it. `session_id` is Claude Code's session id and
  `agent_session_id` Codex's thread id, each stored from the first event
  that carries it. `state` has no CHECK, so that later states need no table
  rebuild. (`internal/store/schema.go`)
- A start runs these execs: the root preparation as `0:0` with PATH only;
  then, as `1000:1000` with `HOME=/outpost/home` and Outpost's PATH,
  `mkdir -p /outpost/home`, `test -d /outpost/repo`, and when the
  repository is missing `sh -c 'rm -rf "$2" && git clone --quiet --branch
  "$0" -- "$1" "$2"' <base> <url> /outpost/repo.tmp` in `/outpost` with the
  hub's `CloneEnv` and nothing else, `git checkout --quiet -b outpost/<n>`
  in `/outpost/repo.tmp`, and `mv /outpost/repo.tmp /outpost/repo`. A
  failed step's failure holds its last 20 lines of output.
  (`internal/tasks/runner.go`)
- A workspace script runs when `test -f /outpost/repo/.agents/<name>`
  exits 0, as `sh -c 'if [ -x "$0" ]; then exec "$0"; else exec sh "$0";
  fi' /outpost/repo/.agents/<name>` in `/outpost/repo`, with standard error
  merged into its output. `setup_done` is set once setup ran, whatever its
  exit code. `POST /tasks/:n/setup` answers 409 "task is not idle or
  working" for any other state, and appends the rerun's script event
  without changing the task's `scripts`, which are the latest start's.
  (`internal/tasks/scripts.go`)
- The secrets a session receives come from
  `secrets.ForSessionSources`, which answers `[]secrets.SessionSecret{Name,
  Value, Scope}`: `secrets.Secret` is the listing type already. The runner,
  not the secrets package, leaves out a secret named like a variable
  Outpost sets (HOME, PATH, `OUTPOST_*`, `ANTHROPIC_API_KEY`,
  `CLAUDE_CODE_OAUTH_TOKEN`, `OPENAI_API_KEY` and `CODEX_API_KEY`) with the
  notice, and records `secret.use` and `team_account.use` in one
  transaction. (`internal/secrets/forsession.go`, `internal/tasks/runner.go`)
- The prompt is the transcript's user event `{text, mode: "queue"}` by the
  owner, appended before the turn starts. A tool result's output is cut at
  the last character start at or before 65536 bytes.
  (`internal/tasks/runner.go`, `internal/tasks/transcript.go`)
- The runner's writes hold a shared lock that `Shutdown` takes exclusively
  to set `stopping`, so no write starts after it. Every exec, the agent
  drivers' included, goes through an engine wrapper that keeps it until
  its `Wait` returns, for `Shutdown` to kill. A start that `Shutdown` ends
  keeps its container; any other failed start removes it and keeps the
  volume. `server.Server.Shutdown` and the end of `Start` stop the runner
  before the database closes. (`internal/tasks/runner.go`,
  `internal/server/server.go`)
- `TestStartSession_Isolation` lowers rapid's `-rapid.checks` to 3 while it
  runs, unless lower already: every check starts 2 to 5 whole sessions.
  (`internal/tasks/helpers_test.go`)

## Messages

- A message keeps the mode it was sent with, in `outpost_messages` and in
  its user event `{text, mode}`: a steered message to a task idle, queued
  or starting is delivered as a turn of its own but stays `steer`.
  Queued messages are delivered oldest first by `created_at`, then by
  insertion. (`internal/tasks/messages.go`)
- A message to an idle task is stored queued and the oldest queued message
  is delivered at once, under the task's lock. A queue is only left on an
  idle task by an agent that could not be started (below), so the new
  message is then answered `queued` and goes after the older ones, rather
  than `delivered` ahead of them. (`internal/tasks/messages.go`,
  `Runner.Message`)
- At a turn's end a task with a queued message goes straight to its next
  turn and stays `working`; it is `idle` only when nothing is queued. The
  same holds at the end of a start whose prompt was sent before.
  (`internal/tasks/runner.go`, `advance`)
- A message delivered when no agent runs (after a start whose prompt was
  sent, or after the agent ended) starts the agent again in the task's
  container, resuming its session, with the secrets the task's latest
  start gave, so no new `secret.use` is recorded. A task this runner did
  not start reads them again, recording their use. An agent that does not
  start writes the notice of the error, leaves the message queued and
  starts the task again, as `Start` does, in a new container: its
  container may be gone (the host restarted while it was idle). That
  start delivers the queued message; when it cannot start the agent
  either, the task is left idle, with the notice. (`internal/tasks/runner.go`,
  `agentFor`, `advance`, `startAgain`)
- A message whose user event was appended and that the agent's run then
  refused is queued again, with the notice `the agent did not take the
  message, which is queued again: <error>`; the run is stopped and the
  task started again as above, so the message is delivered once more and
  its user event appears twice. A steered message to a working Claude Code task whose run has just ended
  is stored queued, and delivered by that end. (`internal/tasks/runner.go`,
  `internal/tasks/messages.go`)
- A delivered message goes to the agent with `Run.Turn`; when Claude Code
  already runs a turn the runner did not start (a message steered just as
  the last turn ended starts one), it is written into that turn with
  `Run.Send`. (`internal/tasks/runner.go`, `give`)
- A turn Claude Code starts by itself, for a message steered just as its
  last turn ended, is reflected in the state: the agent's first text or
  tool call after a result, when it finds the task `idle`, moves the task
  back to `working`, and that turn's result moves it on as any other.
  The state follows the agent's output, so it holds whether or not Claude
  Code folds such a message into the ending turn. (`internal/tasks/
  runner.go`, `follow`, `agentTurnStarted`; `internal/tasks/
  messages_test.go`, `TestMessages_SteerTheAgentTakesAfterItsResult`)
- `POST /tasks/:n/messages` checks, in order: the task is the caller's
  (404), the body is a JSON object, `text` (a string of 1 to 100000
  bytes; absent or not a string answers the same 400), `mode`, then the
  task: archived, failed, a working Codex task steered. `DELETE
  /tasks/:n/messages/:id` answers 404 "message not found" for an unknown
  id, another sender's message, and one withdrawn or cancelled.
  (`internal/tasks/messages.go`)

## Failures, the awake limit and archive

- A failed start appends its notice first and then sets the task `failed`
  with the same message, so a task seen failed always has the notice. A
  start cancelled by an archive, or by a start launched after it, sets
  nothing. The failed task's place under the awake limit goes to the
  oldest queued task. (`internal/tasks/runner.go`, `start`)
- Admission takes the queued tasks lowest number first: whenever `Admit`
  runs (at a create) or a task stops being awake (failed, archived), the
  queued tasks are set `starting` in number order while fewer than
  `MaxAwake` tasks are starting, working or idle. A create answers the
  state the admission gave the task (`starting` or `queued`), not one its
  start reached meanwhile, so of tasks created at once the lowest numbers
  start. (`internal/tasks/limits.go`, `internal/tasks/tasks.go`, `create`)
- `POST /tasks/:n/retry` does not call `Runner.Start` directly: it sets the
  failed task `queued`, clears its failure and admits it like a new task,
  so a retry never runs a container beyond the awake limit; it answers 202
  whether the start began or waits. Its start removes any container of the
  task first. An archived task answers 409 "task is archived", any other
  task that has not failed 409 "task is not failed". `Runner.Start` itself
  still starts without the limit. (`internal/tasks/limits.go`)
- `POST /tasks/:n/archive` sets the state `archived` with `archived_at`
  and cancels the queued messages in one transaction, and cancels the
  task's running start, all under the task's lock; a start waiting for
  that lock to start the agent then gives up. Outside the lock it waits up
  to 30 s for the start to end, stops the agent (marked expected), and
  removes the container with the engine's forced remove, which stops it;
  a removal the engine refuses is logged, and the task stays archived.
  The task's session in the runner, with the secrets its start was
  given, goes too; a failed start forgets those secrets at once. A start
  launched just before the archive, which the archive could not cancel,
  finds the task archived and does nothing. (`internal/tasks/archive.go`,
  `internal/tasks/runner.go`, `start`)
- `tasks.SweepVolumes` takes the tasks archived strictly more than 30 days
  (`VolumeRetention`) before `now`, by `archived_at`, whose
  `files_deleted_at` is null, and sets `files_deleted_at` to `now`. A
  volume that does not exist counts as deleted: the engine cannot tell a
  missing volume from one it failed to remove, so after a failed removal
  the volume is ensured, and one the engine had to create is removed
  again. A volume the engine fails to delete is left for the next sweep.
  `server.startTasks` sweeps once after mounting the task handlers and logs a
  failure instead of refusing the start; `tasks.StartSweeper` sweeps every
  `Options.SweepEvery` and is stopped with the audit pruner.
  (`internal/tasks/archive.go`, `internal/server/server.go`)
- The tests make a clone or a checkout fail on purpose with a `git` placed
  first on the local engine's PATH that exits 128 for that command while a
  marker file exists, and runs the host's git otherwise.
  (`internal/tasks/helpers_test.go`, `shimGit`)

## The transcript's order, a restart and privacy

- Every transcript event goes through `tasks.AppendEvent`, which takes the
  task's `MAX(seq)+1` inside the insert's own transaction; apikit opens
  SQLite with `_txlock=immediate`, so concurrent appends (the agent's
  events, a steered message, a script) queue on the write lock rather than
  read the same last number. (`internal/tasks/transcript.go`)
- At its start, after the volume sweep, the server calls
  `Runner.Recover`, which takes up the tasks a stopped server left on their
  way, not archived, in number order: a task found `working` has its
  prompt counted as sent and is started again with `Runner.Start`; a task
  found `starting` is started again; then the queued tasks are admitted
  while places are free under the awake limit, after the restarted tasks
  took theirs. A failure is logged and the start goes on.
  (`internal/tasks/runner.go`, `Recover`; `internal/server/server.go`)
- A task found `working` shows `starting` while its container is replaced,
  not `idle` at once: its start, like every start, removes the old
  container first, which ends the interrupted agent, and runs
  `.agents/resume`. The notice "the server restarted during this turn" is
  appended by that start once resume has run, just before the task goes
  `idle` (or on to the oldest queued message), so the notice is the last
  event of the interrupted turn and the next message resumes the agent's
  session. A start that fails or is cancelled shows its own failure
  instead, without the notice. (`internal/tasks/runner.go`,
  `startSession`)
- The agent's session id is stored as soon as the driver knows it,
  through `agent.Session.OnSession`, before the agent writes any event:
  Claude Code's at `Start` (the `--session-id` uuid the driver chose),
  Codex's at its turn's `thread.started` line. The prompt always starts a
  new session, even when a session id is stored. A working task that a
  restart interrupted counts its prompt as sent only when its agent's
  session id is stored; with none (Codex stopped before its thread
  started), the start writes the notice and sends the prompt again, to a
  new session, so the prompt's user event appears twice.
  (`internal/tasks/runner.go`, `runAgent`, `Recover`, `startSession`;
  `internal/tasks/transcript_test.go`,
  `TestTranscript_RestartBeforeASessionSendsThePromptAgain`)
- `servertest.Server.Shutdown` shuts the test server down and waits for
  it, once; the cleanup at the test's end calls it again, which does
  nothing, so a test can build a second server on the same directories.
  (`internal/servertest/servertest.go`)

## The CLI

- `outpost tasks create` without `--prompt` reads the prompt from standard
  input, removes one trailing `\n` or `\r\n`, as `workspaces register` does
  with a credential, and refuses an empty prompt with exit code 2 before any
  request. Only the flags given are sent; `--base` is sent as
  `base_branch`. `outpost tasks send` sends `mode: steer` with `--steer` and
  no mode without it, so the server's default, queue, applies.
  `transcript` sends `after` and `limit` only when they are given.
  (`internal/cli/tasks.go`, `newCreateTaskCmd`, `readPrompt`)

## The end-to-end paths

- The Podman smoke test asserts the container's user namespace as Podman
  shows it: a container created with `userns` `auto` is shown with
  `HostConfig.UsernsMode` `private`, so the test asserts `private` and that
  `/proc/1/uid_map` maps root inside to a host uid other than 0, rather than
  the `auto` the check's pseudocode names. (`internal/tasks/podman_test.go`)
- Rootful Podman gives `userns auto` only with a subordinate id range for
  the user `containers` (`/etc/subuid`, `/etc/subgid`) and that user
  present; without them every task start fails with `not enough unused IDs
  in user namespace`. The README's Tests section says so.

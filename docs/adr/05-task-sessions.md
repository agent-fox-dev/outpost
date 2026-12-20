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
  passes on as the end of input. `Kill`'s root exec is
  `sh -c "kill -KILL -<pid>"` as `root`, not itself under `setsid`; a kill
  that fails for an exec that no longer runs is no error.
  (`internal/engine/podman.go`)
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
  waits for that turn's exec to end before starting the next.
  (`internal/agent`)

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

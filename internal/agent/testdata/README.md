# Recorded agent output

The mapping tests of `internal/agent` play these files as an agent's
standard output and assert the transcript events the drivers make of them.
The fake agent of `internal/agent/agenttest/fakeagent` writes the same line
shapes.

## claude-2.1.jsonl

Captured from the real Claude Code CLI, version 2.1.353 (`claude --version`
answers `2.1.353 (Claude Code)`), signed in with a subscription, in an empty
temporary directory, with:

```sh
claude -p --output-format stream-json --verbose --permission-mode bypassPermissions --model haiku \
  "Tell me in one short sentence what you are about to do, then run the shell command: echo hi, then say done"
```

The prompt calls one tool (`Bash`, `echo hi`). The lines are as written, in
the order written, with these values replaced to keep personal details out:
the working directories and memory path of the `system` `init` line (now
under `/outpost/repo` and `/outpost/home`), its messaging socket path, four
user-installed skill names dropped from its `slash_commands` and `skills`
lists, and the account scope key of the `rate_limit_event` line (now
`000000000000`). The `system` `hook_started` and `hook_response` lines come
from a SessionStart hook of the capturing user's settings; they are kept
because Claude Code writes such lines whenever a hook is configured.

## codex.jsonl

**Written by hand, not captured.** The Codex CLI (`@openai/codex`, codex-cli
0.179.0 from npm) was installed to read `codex exec --help` and
`codex exec resume --help`, but no OpenAI account or API key was available,
so no turn could run against a model. The lines follow the documented
`codex exec --json` event shapes: `thread.started` with `thread_id`,
`turn.started`, `item.started` and `item.completed` with an `item` of type
`reasoning`, `command_execution` (`command`, `aggregated_output`,
`exit_code`, `status`) and `agent_message` (`text`), and `turn.completed`
with `usage`. What a run with an invalid key did write confirms the shapes
of `thread.started`, `turn.started`, `error` (`message`), an `item.completed`
of type `error` and `turn.failed` (`error.message`), and that
`codex exec` reads its key from `CODEX_API_KEY` and appends piped standard
input to the prompt until it is closed. Replace this file with a real
capture when an account is available:

```sh
codex exec --json --dangerously-bypass-approvals-and-sandbox --skip-git-repo-check \
  "Run the shell command: echo hi, then say done" </dev/null
```

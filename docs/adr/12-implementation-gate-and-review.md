# Implementation, gate and review: decisions the code follows

Package `12_implementation_gate_and_review`. Each entry is a rule the code
follows where the specification said something else or nothing, with
where it lives.

## Counting what the hub holds

- An item session's agent has no hub credential, so Outpost pushes for
  it. For the implementer and a rework, Outpost pushes the `head` of
  af-impl's result with the hub's credential only when the result says
  `pushed: true`, then fetches the branch and counts what the hub holds.
  A session's claim never makes a version, and a result whose head is an
  earlier commit gives none. Planner steps keep package 11's push.
  (`internal/items/versions.go`: `countEnded`, `implResult`, `fetchBranch`)
- `agentTurn` turns an error result into an error before the step's end
  runs. For the implementer and a rework the result's subtype is kept,
  the branch is still fetched and counted, and only a session that ran
  out of turns and gave no version raises `session_limit`; any other
  error raises `session_failed`. (`turnFailed`, `failAs`)
- The work is counted from `base_sha`: the head `item-<n>` was created at,
  or for a planned item the branch's head, recorded at the first
  implementer start. (`Handlers.recordBase`)
- `session_limit` is answered by the handler of `session_failed`, which
  retries the item's `failed_step`; a rework's retry reuses its findings
  file. (`onSessionFailed`)

## Steps and the loop

- The gate and the code review are session steps, not goroutines:
  `begin` clears `step_due` and `RecoverAtStart` restores it from the
  running session's row, so a restart starts the step again.
  (`internal/items/session.go`, `gate.go`, `review_impl.go`)
- On Parley a version's gate waits for the change's version of its head:
  the loop asks the hub again for up to 3 ticks, then leaves the notice
  `change <n> has no version for <sha7>`. Every check report of a
  version still without one asks once more, and reports nothing when
  the hub has none. (`awaitHubVersion`, `reportCheck`)
- The default branch's head, against which the dependencies are read, is
  read with `git ls-remote <clone URL> refs/heads/<default>` under the
  hub's clone environment: plain Git has no ref API. (`start.go`)
- `waiting for package <id>` is noticed once per id: the item keeps the id
  it last noticed, and a different first unfinished package notices
  again. (`outpost_items.deps_waiting`)
- The dependency probe mounts a volume of its own at `/outpost`, removed
  with the container within a minute after it ends.
  (`Handlers.dependencies`)
- The loop starts a ready item only while no session of it runs: a
  give-back's session runs with no step due, and starting the item under
  it made the give-back fail. (`startIfFinished`)
- A dependency probe that fails is not run again at the same head of the
  default branch for a minute (`probeRetry`): the loop checks ready items
  before it starts any due step, so a probe failing on every tick would
  hold every other item's steps. The failure is kept in memory; a restart probes
  again. (`probeWaits`, `probeFails`)
- The merge base of a version, for the files it touches and for the
  reviewer, is taken with the default branch fetched from the
  workspace's own repository into `refs/remotes/outpost-default/`, never
  `origin`: on Parley `origin` is the item's fork, whose default branch
  stays where the fork was made. (`fetchDefault`)

## Hubs

- `hub.Change` has no draft flag. `MarkReady` takes the change, and items
  decides from `items.Change.Draft`. `ChangeVersion` answers nil on
  GitHub and Git; `MarkReady` and `ReportCheck` do nothing on Git.
  (`internal/hub`)
- GitHub's commit statuses and GraphQL `markPullRequestReadyForReview`
  are written from GitHub's documented shapes, and fakegithub refuses
  what GitHub refuses: an unknown field, a bad state, a description over
  140 characters. (`internal/hub/github.go`,
  `internal/testutil/fakegithub`)

## Review

- The code review's prompt begins `Review the implementation of the
  specification package`, which the fake agent routes to the review
  queue it shares with the plan review. (`codeReviewTurn`,
  `internal/agent/agenttest/fakeagent`)
- A finding's `file`, `line` and `output` are kept for a version's
  review and stripped from a plan review's. (`internal/items/review.go`)

## Take-over

- A take-over stops the running session. A session ended by it, the
  item held `taken_over`, raises no decision. (`handOver`, `session.end`)
- A take-over cancels the item's open requests and decisions, as
  abandoning does: an answer given while a person holds the branch would
  act on a version the give-back may replace. The give-back raises again
  what still holds (a blocked version asks once more). (`handOver`)
- The gate's summary is the tail of the first command that failed; a
  failing command with no output gives `gate failed`. (`gateVerdict`)

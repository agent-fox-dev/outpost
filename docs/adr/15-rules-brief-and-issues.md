# Rules, the brief and issues: decisions the code follows

Package `15_rules_brief_and_issues`. Each entry is a rule the code follows
where the specification said something else or nothing, with where it
lives.

## Recording a rule

- asks does not import rules: rules sets the hook `asks.OnRecord` in its
  `init`, and both answer routes call `asks.Record` after the answer
  commits, then add its result as `rule` to the response
  (`asks.WithRule`). The rule handlers are per server and reach the hook
  through request middleware (`rules.Handlers.Middleware`).
  (`internal/asks/record.go`, `internal/rules/rules.go`)
- The rule's git work runs in a one-shot container of the workspace's
  image on a volume of its own, `outpost-rules-<workspace>-<uuid8>`,
  removed after; the commit script exits 12 for a failed write and 13 for
  a failed push, which name the failed step. A row is inserted before the
  work so its id names the branch, and deleted when a step fails.
  (`internal/rules/rules.go`: `write`, `box`, `commitScript`)
- The rule decision is of kind `rule`, addressed to its author: a task's
  decision of that kind goes to `To`, like an approval, and only the
  addressee may answer it. `decisions.OnValidate` lets rules refuse a
  revise without text before the answer is stored.
  (`internal/decisions/decisions.go`, `routes.go`, `internal/rules/approve.go`)
- A rule's file is its own: a decision file the default branch or another
  open rule holds takes `-2`, `-3` and on, and an ADR's number skips those
  of the workspace's open ADR rules as well as the default branch's. The
  commit script commits nothing for an unchanged file, so a revise to the
  same text asks again rather than failing. (`taken`, `box.free`,
  `commitScript`)
- A change opened for a rule whose write then fails is abandoned again,
  logged when the hub refuses. (`dropChange`)
- There is no title column: a revise takes the title from the first line
  of the stored text, and an ADR keeps its heading and `Status: accepted`;
  a steering rule's revise replaces its own line, the last with its
  text, since an earlier rule may hold the same line.
  (`internal/rules/template.go`: `revised`, `steeringWith`)
- A revise that fails leaves its notice and asks the rule decision again
  with the text as it was; a discard whose change the hub keeps open
  discards the rule all the same, with a notice. A rule decision outlives
  its task, so the inbox and the brief keep it after the task is archived
  (`asks.Live`). (`internal/rules/approve.go`: `notRevised`, `discard`)

## Landing a rule

- `Hub.AbandonChange` discards a rule's change: Parley's abandon,
  GitHub's pull request closed, nothing on Git.
- `land` reads the rule again under the workspace's lock and lands only
  an approved one: a second land waiting on the lock answers 409 `rule is
  landed`.
- The check that no item of the workspace is landing runs once, as the
  landing starts; an item may start landing before `Hub.Land` answers.
  Closing that window needs a claim the item landing (package 13) also
  honours, and is left open.
- On Parley a rule's change without a stored version reads it with
  `ChangeVersion`; none for the head is the reason `change <n> has no
  version for <sha7>`. (`internal/rules/approve.go`: `landChange`)

## The brief and the stats

- The runner records each result's usage in `outpost_turn_usage` against
  the account the task's last `turn` event names and its owner (NULL for
  a team key), 0 and 0 when the result carries none.
  (`internal/tasks/runner.go`: `recordUsage`)
- Item moves are recorded in `outpost_item_moves` by an `items.OnStateTx`
  subscriber, in the moving transaction, so a move rolled back leaves no
  record. The brief and the stats count moves, not the item's current
  state. (`internal/brief/moves.go`, `internal/items/state.go`)
- `Due` takes `time.Date`'s instant for the local day, except that a time
  a daylight-saving change repeats is taken at its first occurrence, where
  `time.Date` gives the second. A brief sent earlier the same local day,
  before a change of the time or the zone, is not sent again that day.
  (`internal/brief/schedule.go`: `Instant`, `Due`)
- A brief's send updates `last_sent_at` only from the value it read, so
  two runs at once send one brief. (`internal/brief/brief.go`: `send`)

## Issues

- `items.Abandon(ctx, tx, n, actorID)` is the one abandon: it records
  `abandoned_by` and moves the item. The item route, every answer that
  abandons and the failed repair (with no actor, told as `Abandoned by
  Outpost`) call it. (`internal/items/state.go`)
- The issue updates are queued by an `items.OnStateTx` subscriber in the
  moving transaction, so a move rolled back tells nothing; `abandoned_by`,
  set in the same transaction, names who abandoned. `RunIssueUpdates` is a method
  of `rules.Handlers`, which holds the hub opener, rather than a package
  function; it runs one at a time. Retries are timed from the first
  attempt. GitHub's done is a comment whose close is queued when it is
  sent, so a failing close is retried alone; Parley's is one close
  carrying the comment. (`internal/rules/issues.go`)
- The end-to-end server reads `OUTPOST_ISSUE_TICK` like the other test
  timers. (`cmd/outpost/engine_local.go`)

## The command line

- `outpost brief set` has `--off`, which sends `time: null`, so the brief
  can be turned off from the terminal. (`internal/cli/brief.go`)

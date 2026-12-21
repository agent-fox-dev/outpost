# Landing, verifying and publishing: decisions the code follows

Package `13_landing_verifying_and_publishing`. Each entry is a rule the
code follows where the specification said something else or nothing,
with where it lives.

## The landing pass

- One pass per workspace runs at a time, in a goroutine of its own
  started by `RunOnce`, in this order: verify the landed items, revert
  the landings due to be, publish the verified items, land the first
  waiting item. A landing that verifies, publishes and releases the
  workspace's landing in one pass lets the next item land in the same
  pass. (`internal/items/land.go`: `landPass`)
- The pass outlives the tick that started it, but `Stop` cancels it: a
  landing cut short by a shutdown records nothing, and the next start
  tries again. (`landPass`, `internal/items/loop.go`: `Stop`)
- An item is tried at most once a tick, measured on the server's clock
  from its last row of `outpost_item_lands`. (`attemptedWithin`)
- The workspace's landing (`landing_item`) is taken for the attempt and
  released by every attempt that does not land; a repair item never
  takes it. It is released when the item moves to `done`,
  `implementing`, `planning` or `abandoned`.
  (`land`, `recordLanding`, `internal/items/state.go`: `landingMoved`)

## Git work

- The merge of a plain Git landing, the list of files a version touches
  for its approvals, the revert commit on GitHub and Git, and the branch
  re-created after a revert are made in one-shot containers of the
  workspace's image, each on a volume of its own
  (`outpost-land-i<n>-<uuid>`) removed afterwards, not in the item's
  container, which may be gone by then. (`gitWork`, `mergeHere`,
  `approved`, `internal/items/repair.go`: `undo`, `reapply`)
- A Git merge that stops on a conflict is aborted and counts as a
  conflict; any other failure, a refused push included, is a failed
  attempt. (`mergeScript`)
- A land call that fails is followed by a read of the change
  (`Hub.ChangeLanded`: Parley's `GET .../changes/{n}`, GitHub's pull
  request): a change that landed is the landing, so an answer lost to a
  timeout, or a retry of a landing that happened, moves the item on and
  never counts as a failure or a conflict. A landing cut short by a stop
  records nothing; what the hub did is recorded even when the stop comes
  after it. A Parley landing read until it ends maps `conflict` and
  `blocked` as the immediate answers do. (`land`,
  `internal/hub/parley.go`: `Land`, `ChangeLanded`)
- A person's abandon of a `verifying` or `publishing` item, or of a
  `landing` item while it holds its workspace's landing, is refused: its
  change is, or may be, on the default branch, and only a failed repair
  reverts a landing. Outpost itself still abandons a verifying repair
  item whose health fails. (`landedOrLanding`)

## Approvals

- An approval is asked once per version and approver, recorded in
  `outpost_item_approvals` with the decision's id; a version lands when
  all of its rows are approved. A reject cancels the version's other
  open approvals. (`approved`, `onApprovalAnswer`)

## Repair and revert

- A repair item abandoned by any path marks the item it repairs for a
  revert in the move's own transaction (`revert_due`), not through an
  `OnState` subscriber, which is called without the transaction; the
  landing pass then does the revert. The repair's own landing, when it
  landed, is reverted first. (`landingMoved`, `revertLanding`)
- A repair whose health fails is abandoned by Outpost, which leads to
  the same revert. (`internal/items/repair.go`: `repaired`)
- Each revert is recorded as soon as the hub has made it, the item
  moving to planning in the same transaction, and `revert_due` is
  cleared only once the health command has run on the default branch
  after it. A pass that finds the revert due on an item no longer
  verifying runs that health command on the synced tip and reverts
  nothing again. (`revertLanding`, `undoLanding`)
- The output of the `H1` finding and the plan decision's body is the
  health check's failure reason as package 04 gives it: `exit code <n>`,
  a newline and the command's output. (`health_output`)
- The health output that broke the default branch is kept on the item
  (`health_output`) for the new plan decision and the `H1` finding; the
  revert commit is kept (`revert_sha`) so that approve re-applies the
  change with `git revert <revert>`. Approve of a plan of an item not
  reverted keeps package 11's handling. (`reapply`,
  `internal/items/decide.go`: `onPlanAnswer`)
- A verifying item is verified only while it has no repair under way
  and no revert due. (`internal/items/verify.go`: `verifying`)

## Origin

- `origin` is asked once while one is open for the item: a landing that
  finds origin diverged, a publish that cannot sync or push, and the
  third failed land attempt all raise it only when none is open. Retry
  clears the item's failed attempts and wakes the loop. A failed land
  attempt counts toward the three only after failures: a conflict or a
  block ends the row, and the decision lists the failed attempts'
  reasons alone. A push that fails for any reason asks at once; the spec
  names a refused push and says nothing of one that is not answered.
  (`internal/items/publish.go`: `askOriginIn`, `onOriginAnswer`)
- Failed syncs are counted per workspace (`sync_failures`), by the
  landing and the publishing alike, and a sync that works restarts the
  count. Once three fail in a row, each further failure asks again
  until one works. (`syncFailed`, `syncWorked`)

## Policy

- On GitHub, whose recheck never holds a workspace, the answer to a
  policy decision reads the protection before the recheck, so that a
  protection still lacking the checks keeps the workspace held without
  a moment green. (`onPolicyAnswer`)

## The done section

- `DELETE /api/v1/me/done/{id}` takes the scope of reading items, as
  `DELETE /api/v1/me/mentions/{id}` takes none of its own: it removes
  only the caller's own inbox entry, and the item keeps its history.
  (`registerDone`)

## Tokens

- The claude-code mapping passes a result line's `usage` (input and
  output tokens) on in the result event; each item session adds it to
  its row. (`internal/agent/claude.go`, `internal/items/session.go`:
  `addUsage`)

## Files beyond the plan's touches

- `internal/items/start.go`: the ready items' start skips a red
  workspace's items but its repair item, which starts first, as the due
  steps of `loop.go` do; without it a red workspace would start new
  implementers.
- `internal/workspaces/session.go` and `workspaces.go`: the session's
  and the workspace's rows carry the health command, the state, the
  healthy head and the landing item the landing reads.
- `internal/agent/claude.go` and `agent.go`: the result event carries
  the usage (see Tokens).
- `internal/testutil/gitrepo/gitrepo.go` and
  `internal/agent/agenttest/agenttest.go`: the test support of the fakes
  the tasks touch (a merge and a revert of a bare repository, the fake
  agent's usage file).

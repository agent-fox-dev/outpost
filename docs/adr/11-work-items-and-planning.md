# Work items and planning: decisions the code follows

Package `11_work_items_and_planning`. Each entry is a rule the code
follows where the specification said something else or nothing, with
where it lives.

## Item sessions

- An item session reaches its owner's account through the egress proxy,
  as a task session does. Since package 20 the claude driver holds
  placeholders, never a credential, so a session that bypassed the proxy
  could not authenticate. The item's proxy credentials are the client
  `i<n>` and a proxy secret of its own, stored on the item when its first
  session begins and kept while it lives; the session gets the proxy's
  URL with them, the proxy's CA, and `NO_PROXY=localhost,127.0.0.1`.
  (`internal/items/session.go`: `outpostEnv`, `noProxy`;
  `internal/server/server.go`: `startGuard`)
- An item session gets no MCP configuration and no session token: the
  planner, the reviewer and a revision work on the volume and the branch
  alone, and read nothing of Outpost's API. (`internal/items/session.go`)
- Every item session runs `speca --version` in its container before the
  agent starts. A supported version is recorded on the workspace with
  `workspaces.RecordSpecVersion`; any other refuses the session with
  `workspaces.RecordSpecProblem`, and a refused planner session moves the
  item back to `new` by the event `refused` instead of failing it.
  (`Handlers.refuse`, `internal/workspaces/checks.go`)
- A session's volume is `outpost-item-<n>`, mounted at `/outpost`, with
  the home `/outpost/home` and Outpost's files under
  `/outpost/home/.outpost`. (`items.Volume`, `VolumeMount`, `FilesDir`)
- An item's volume is kept for 30 days (`tasks.VolumeRetention`, as an
  archived task's) after the item became done or abandoned, for a person
  to recover what it holds, for instance after a take-over. `items.Move`
  sets `ended_at` on the move to either state; `items.SweepVolumes` takes
  the items in them whose `ended_at` (or, for an item that ended before
  the column was kept, `updated_at`) is strictly more than 30 days before
  `now` and whose `files_deleted_at` is null, deletes the volume with
  `tasks.RemoveVolume`, and sets `files_deleted_at`. It runs in the
  server's task sweeper, after `tasks.SweepVolumes`. (`internal/items/sweep.go`)
- Every session resets the working copy (`git reset --hard`, `git clean
  -fd`) before it checks out the item's branch: af-spec refuses a working
  tree with changes, so what a failed session left would fail every retry.
  (`Handlers.checkout`)
- A session's end writes nothing for an item that ended meanwhile: the
  session_failed decision, the recorded package and the split items are
  each written only in a transaction that finds the item neither done nor
  abandoned. (`live`)

## The item loop

- `server.Options.ItemTick` is how often the loop starts the due steps:
  zero means `items.ItemTick` (5 s), and a negative value runs no loop, so
  that a test drives each step itself. `OUTPOST_ITEM_TICK` sets it in the
  local engine's test build. (`internal/server/server.go`,
  `cmd/outpost/engine_local.go`)
- A session that runs an agent is started only for an owner who has a
  claude-code account; until then the item stays due, and the notice
  `planning waits: connect an account for claude-code` is added once. The
  steps that run no agent, activation and `given_back`, start without one.
  (`Handlers.RunOnce`)

## Planning and review

- Giving back an item that is planning makes the step `given_back` due.
  It runs no agent: it reads the pushed head of the item's branch and
  reviews a package that validates there, else plans again. The route
  answers at once instead of waiting for a container.
  (`StepGivenBack`, `givenBackCheck`)
- The findings of the next revision are kept in the column
  `outpost_items.findings` until the revision session writes them to
  `findings-<k>.json`, `k` being `findings_count` plus one; `findings_count`
  counts a findings file only once its revision succeeds. The owner's
  `revise` adds a person's finding `P<k>`, its text the comment, or `The
  owner asked for a revision without a comment.`
  (`internal/items/review.go`, `internal/items/decide.go`)
- The plan decision's draft change is opened with
  `hub.Hub.OpenDraftChange`: a Parley change from the source
  `<repo>--i<n>`, or a GitHub draft pull request. Plain Git has none, and
  the body says `none; Git has no changes, so the plan is on the branch
  item-<n>`. (`draftChange`)
- Activation commits as `Outpost <outpost@outpost.invalid>`, so that it
  needs no identity in the image's git configuration. It first reads the
  package's status with `speca <NN>`: run again on a branch whose package
  is already active (after a stop between its push and its record), it
  skips the status move and the commit, and records the package.
  (`activate`, `packageStatus`)
- A review round is counted in the transaction that stores its outcome:
  a review whose outcome could not be stored runs again as the same
  round. (`reviewed`, `setRound`)
- A package is read from the default branch, for an item made of a
  package, by a probe of its own (container and volume
  `outpost-package-<uuid>`), which clones the branch and runs `speca
  <NN>`, the same way the spec probe of a workspace runs.
  (`probePackage`, `internal/items/sources.go`)

## Tests

- The fake speca is `agenttest.InstallSpeca(t)`, a `*Speca` whose
  directory a test adds to the engine's `PathDirs`, with
  `SetSpecaVersion` and `RemoveSpeca`; `agenttest.Install` keeps its
  signature for its callers. The fake agent's planner and reviewer modes
  write the embedded package under `agenttest/testdata/package` and the
  verdicts a test scripts in the session's home.
  (`internal/agent/agenttest`)
- The plan decision's body is checked once per hub: plain Git
  (`TestPlanDecision_Body`), Parley and GitHub.
  (`internal/items/review_test.go`)

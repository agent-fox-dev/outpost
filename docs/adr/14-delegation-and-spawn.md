# Delegation and spawn: decisions the code follows

Package `14_delegation_and_spawn`. Each entry is a rule the code follows
where the specification said something else or nothing, with where it
lives.

## Offers

- An offer lives in `outpost_offers`, one open offer per piece of work
  (a unique index on open offers), and its question is a confirm request
  of source `offer:<id>` addressed to the receiver alone. The answer
  handler applies the accept; when the accept fails it records nothing
  and asks the receiver again with `the offer was not applied; answer
  again`. (`internal/delegation/offer.go`: `create`, `answered`,
  `accept`)
- Cancelling the request of an open offer (the task archived, the item
  abandoned) withdraws the offer through `asks.OnCancel`, so no open offer
  outlives its work. An item taken over keeps its offer: the takeover
  cancels the item's requests through `asks.CancelForHold`, which skips
  the sources `asks.KeepWhileHeld` names. (`cancelled`,
  `internal/asks/requests.go`: `OnCancel`, `CancelForHold`)
- An Admin's reassign withdraws the work's open offer in its own
  transaction, by the Admin (`withdrawOpen`; items through
  `items.OnReassign`), and an accept refuses work its maker no longer
  owns without asking again; nor is the receiver asked again when the
  offer closed while the answer was applied. (`internal/delegation/reassign.go`,
  `offer.go`: `accept`, `answered`)
- tasks and items do not import delegation: delegation sets
  `tasks.OfferFor`, `items.OfferFor` and `tasks.Reassign` in its `init`,
  and the create and patch routes call them. (`internal/delegation/assign.go`,
  `reassign.go`)

## A new owner's next turn

- `tasks.HandOver` changes the owner and sets `restart_due`; a turn
  already running finishes on the old account. The next turn, before it
  resolves its account, stops the agent, clears the cached secrets,
  resolves the new owner's account, sets `user.name` and `user.email` in
  `/outpost/repo`, restarts the services and starts the agent with
  `--resume`; with a container, the session token is reissued to the new
  owner, since the previous owner's may be revoked with them. A session
  started later does the same at its start. The task reassign runs under
  the task's lock, so no turn starts on the old owner's account between
  its checks and its commit. (`internal/tasks/sleep.go`: `reassign`)
  (`internal/tasks/runner.go`: `restartForOwner`, `takeOwnersAccount`,
  `commitAs`)

## Spawn

- The pushed head is read in the parent's container with `git ls-remote`
  of the parent's remote (its fork on Parley), and the same script
  fetches it and origin's base branch and runs `git merge-base
  --is-ancestor`; a head the base branch holds, or no head, is 409 `push a
  starting commit first`. The spec named `Hub.ResolveRef`, which plain
  Git answers with a capability error. (`internal/tasks/runner.go`:
  `headScript`, `PushedHead`)
- A child task's clone fetches the parent's branch from the parent's
  remote into `refs/outpost/parent`, creates `outpost/<m>` at the starting
  commit and pushes it to origin; a spawned item's first session does the
  same for `item-<m>`. (`childScript`, `internal/items/session.go`:
  checkout)
- The checks run in a fixed order and the first refusal answers: brief,
  caller, agent and model, mode, workspace and whether it takes items,
  the pushed commit, the repository, the child's mode, the day's limit.
  The count is taken inside the transaction that creates the child, so a
  refusal or a failure takes no place. (`internal/delegation/spawn.go`:
  `spawn`, `count`)
- `parent_kind` tells a spawned child (`task`) from an item's split child
  (`item`): the item view's `parent` and the split's once-only check read
  only `item`. (`internal/items/items.go`: `itemColumns`,
  `internal/items/planning.go`: `split`)
- A child task's result is the agent's last text of its first turn,
  through `tasks.OnResult`. An item's is its first move to `ready`,
  `done` or `abandoned`: `items.OnState` runs inside the moving
  transaction, so a goroutine writes `result_sent` once that transaction
  has committed and sends the message only if the item is still in that
  state. A result that cannot be sent is logged and marked unsent, so the
  child's next result is sent instead. (`taskResult`, `itemMoved`,
  `itemResult`, `unsent`)
- A spawned task whose admission fails exists and waits queued: the
  spawn answers 201 and the failure is logged. (`internal/tasks/tasks.go`:
  `Create`)
- An item's checkout starts at `base_sha` only for a spawned item
  (`parent_kind` `task`); for other items that column is the first
  implementer's head. (`internal/items/session.go`)
- The item loop's context carries the task runner (`items.Options.Context`,
  set by the server), so the loop's state hooks reach tasks.
  (`internal/server/server.go`)

## Audit

- `tasks.Grant` and `tasks.Ungrant` record `task.grant` and
  `task.ungrant` themselves, so every grant (the route, an accept, a
  mention's yes through `GrantWatch`) is audited the same way.
  (`internal/tasks/access.go`)
- `decision.answer` keeps package 12's details `{kind, option}`.
  (`internal/decisions/routes.go`)
- `item.takeover` is recorded in `handOver`, which both the route and a
  decision's take over call; the actor is the member named by username.
  (`internal/items/planning.go`)

## Tests

- `TestSpawn_Mode` draws parent mode, agent, kind and asked mode with
  rapid against `delegation.ChildMode`, the rule the route applies.
- `TestAudit_Actions` draws sequences of the actions that can repeat on
  one fixture; the actions that change the fixture for good run once, in
  order, in `TestAudit_EveryAction`.
- `TestE2E_Spawn` pushes in the task's first turn and calls `spawn_task`
  in its second: the fake agent runs a prompt either as tool calls or as
  MCP calls.

## Files beyond the plan's touches

- `internal/delegation/delegation.go` holds the new package's doc.
- `internal/items/loop.go` takes `Options.Context`, so the loop's state
  hooks reach the task runner.
- `internal/tasks/services.go` gains `stopServices`, which the owner's
  restart calls before it starts them again.
- `internal/tasks/sleep.go` holds `PATCH /tasks/:n`, where the owner
  field enters the reassign and a session's own change of owner is
  refused.
- `internal/delegation/fixture_test.go` is the fixture the package's
  tests share.

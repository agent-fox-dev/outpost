---
spec_id: "14"
spec_name: "delegation_and_spawn"
title: "Delegation and spawn"
status: "archived"
created_at: "2026-12-19T18:14:34Z"
intent_hash: "0e3fbc10e9ead6b6c452a426a0fa3cfd1aa484bd022a9f15a5837f9fc6e97813"
contract_hash:
  requirements.json: "d8a90aad5b490fe5cdd7c6dd315efa94ff21f303109fa0519d71e266deb95b76"
  tasks.json: "242bce84ea79840c7eb4db7bed4fca92a81c849d682475dba264abe9498b8350"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---

# Delegation and spawn

## Intent

Work changes hands on purpose and on the record. An owner offers a task or
an item to a member, who accepts or declines; work can be created for
someone and waits for them; an Admin moves idle work away from someone who
has left. An interactive agent can hand a piece of its work to a new child
task or item, under the same owner and never with more power than itself,
and hears back once. Every change of hands, every access change and every
take-over is in the audit log.

## Goals

- A hand-over switches the owner, the agent account, Git credentials and
  personal secrets at the next session, and the previous owner keeps
  Driver access.
- Work created for another member starts only once they accept.
- `spawn_task` creates a child from a pushed commit, owned by the parent's
  owner, no more permissive than the parent, unable to spawn, and limited to
  50 a team a day.
- The audit log records access changes, hand-overs, reassignments,
  take-overs, spawns, acceptances and decision answers, kept 1 year.

## Non-goals

- An admin taking over running work: reassigning running work answers
  `409`.
- Spawning from an item's sessions: only interactive agents spawn.
- Rules, brief and issues (`15`), the web UI (`16`), GitLab (`17`).

## Background

Tasks (`05`) and items (`11`) have one owner; `10` gives tasks roles
(`tasks.Role`) and grants; `08` gives requests that a member answers in
the inbox (`asks.CreateRequest`, and `09`'s `asks.RegisterAnswerHandler`
for a source prefix); `03` gives the audit log (`audit.Record`, pruned
after 365 days); `06` gives MCP tools and session tokens limited to their
task.

## Requirements

### Hand over

`POST /api/v1/tasks/<n>/offer` and `/items/<n>/offer` {to} by the owner
create an offer and a request to that member, "Accept task <n> '<title>'
from <username>?", in their inbox; `yes` accepts, `no` declines, and the
owner may withdraw it while open. On accept the owner becomes the member;
the agent restarts before the next turn on their agent account and personal
secrets, committing as them; the previous owner of a task gets a `driver` grant; every open
child task and item of the work is offered to the same member. One open
offer per task or item; an offer to oneself or to a non-member answers
`400`.

### Assign at creation

A task or item created with `for` (a member) is created by the caller,
owned by the caller and offered at once; it is not started, and an item
not planned, until the member accepts. A decline archives such a task with
the notice "declined by <username>"; an item stays `new` with its
creator.

### Reassign

An Admin reassigns (`PATCH /api/v1/tasks/<n>` {owner}) a task whose owner
has left the team and that has no turn running and no session starting;
running work answers `409` "task is running", and work whose owner is a
member answers `409` "the owner is still a member; offer it instead".

### Spawn

`spawn_task` {brief, workspace, agent, model}, offered to a task's agent
through MCP (`POST /api/v1/tasks/<n>/spawn` with its session token),
needs the task's branch pushed with a commit of its own; without it the
call answers `409` "push a starting commit first". In a workspace with a
spec root it creates a work item from the brief whose branch starts at that
commit; otherwise an interactive task on a new branch from it. The child is
owned by the parent's owner, runs in a mode no more permissive than the
parent's, cannot spawn (`403` "a spawned task cannot spawn"), and its first
result goes back to the parent once, as a message by `outpost`. A team
spawns at most 50 children a UTC day (configurable); the next answers
`429` "spawn limit reached; resets at <time>".

### Audit

The audit log records access changes, grants, hand-overs (offer, accept,
decline, withdraw), reassignments, take-overs and give-backs, spawns and
decision answers with who answered, each with its actor and subject, and
keeps them 1 year.

### CLI

`outpost tasks offer|reassign`, `outpost items offer`, `outpost offers withdraw`,
`--for` on `tasks create` and `items create` call these endpoints.

End-to-end: A offers a task to B; B accepts in the inbox; the next turn
runs on B's account and A can still drive it. And: an agent pushes a
commit and calls `spawn_task`; a child task starts from that commit, owned
by the parent's owner; its first result arrives in the parent once.

## Design Decisions

1. An offer is a request of `08` with the source `offer:<id>`, so it
   lives in the inbox and is answered in one call; the offer row keeps its
   state (`open`, `accepted`, `declined`, `withdrawn`).
2. "Open children" are tasks and items whose `parent` names the work and
   that are not archived, `done` or `abandoned`.
3. A child's mode is `auto` when the parent's is `auto`, else the mode
   asked for; codex children of an `auto` parent are refused `409`
   "codex runs only in full; the parent is auto".
4. A pushed starting commit is the task's branch on the hub
   (`Hub.ResolveRef`) at a sha that is not an ancestor of the base
   branch's head.
5. A child task's first result is its first turn's result text; a child
   item's is its first move to `ready`, `done` or `abandoned`. The parent
   receives "Result of <task|item> <m>: <text>" through
   `tasks.SendSystem` with the reason "a child's result".
6. The day's count is kept per team in `outpost_spawn_counts` keyed by UTC
   date; `Options.SpawnsPerDay` (50) configures it.
7. Git credentials are the workspace's, not a member's, so a hand-over
   switches the agent account, the personal secrets and the commit author;
   the agent is restarted with `--resume` before the next turn.
8. A child is never more permissive than its parent: under an `auto`
   parent a child task runs `auto`, and a child that would run in
   `full` (a codex task, or any work item) is refused.
9. A child starts in the parent's workspace or another workspace of the same
   repository, where the parent's pushed commit exists.
10. `spawn_task` takes the task's number like every task tool, and the
   session token's limit refuses another task's.
11. Owner routes of this package (offer, withdraw, reassign) refuse a
   session token with `403`: "a session cannot do this" on its own task's
   routes, package 06's "this token is limited to task <n>" elsewhere. An
   agent cannot give its own task away.
12. `internal/tasks` and `internal/items` reach `internal/delegation` only
   through function variables it sets at init, so no import cycle forms.
13. Subscribers of `items.OnState` never write in the callback, which has
   no transaction: they act from a goroutine whose own write transaction
   waits for the move's to commit, and they check the state again first.

## Dependencies

- `03`: the audit log and accounts.
- `05`: tasks and their runner.
- `06`: MCP tools and the session token's limit.
- `07`: `Hub.ResolveRef` and `tasks.SendSystem`.
- `08`: requests in the inbox.
- `09`: `asks.RegisterAnswerHandler` and modes.
- `10`: roles and grants.
- `11`: items.

## Verified External API

None beyond the packages it builds on.

## Glossary

- **offer**: a proposal to hand a task or item to a member.
- **child**: a task or item spawned by a task's agent.

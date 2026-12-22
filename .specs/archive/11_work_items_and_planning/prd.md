---
spec_id: "11"
spec_name: "work_items_and_planning"
title: "Work items and planning"
status: "archived"
created_at: "2026-12-19T18:03:18Z"
intent_hash: "1ac64617bc91e7fef8ff4bc2964eb31f2dd703eb004c5ca66f40f4077fcf23ad"
contract_hash:
  requirements.json: "87b3ffe7e1798f1c3caf22fb231791fcd64f3e6ff357864106248cf09812a218"
  tasks.json: "337b546a0b12f398d21f8bd131913f7ec2c24a210d895340cd05822473b7c102"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---

# Work items and planning

## Intent

A team hands Outpost a unit of work, a work item, and Outpost turns it into
an approved plan without anyone driving a session: a planner agent writes a
spec package for it on the item's own branch, a reviewer with a fresh
context checks the package against what was asked, and the item's owner
approves, revises or abandons the plan in one decision. Items come from
typed text, a hub issue, a spec package already active on the default
branch, or an interactive task promoted to an item. This package carries an
item from `new` to `ready`; implementing, landing and publishing it are the
packages that follow.

## Goals

- A member creates an item from text, an issue, an active package or a
  task, and every member can read it, its state and its thread.
- A planned item reaches its `plan` decision with a package that validates,
  a reviewer's verdict, the files it expects to touch and the protected
  paths those files select.
- `approve` activates the package on the item's branch and the item is
  `ready`; `revise` sends the comment back to the planner; `abandon` ends
  the item.
- No item session starts on a workspace whose spec is missing or outside
  `>= 1.6.3, < 2.0`, and the item says which version was found.

## Non-goals

- Implementing, gating and reviewing an item's code (`12`), landing,
  verifying and publishing it (`13`), delegation (`14`), rules, the brief
  and issue comments (`15`), the web UI (`16`) and GitLab (`17`).
- Writing or editing spec package files: the planner agent does, through
  `af-spec`; Outpost only runs spec's commands.
- Items on a workspace whose `items_allowed` is false.

## Background

Packages `03`–`10` give Outpost accounts and secrets, workspaces on hubs,
agent sessions in containers, an event stream and MCP, requests, decisions
and notifications, notes, and roles on tasks. nightshift's item engine is
the reference behaviour: it plans with `/af-spec <input> --unattended
--number <NN> --no-activate --result <file>` (`--defect` for a defect, and
`<package> --findings <file>` for a revision), reserves the package number
as one more than the highest prefix under `.specs/` and `.specs/archive/`
on the default branch and every number an open item holds, and records the
activation as `chore: activate package <NN_name>`. The `af-spec` result
file (`af-spec-result.v1.json`) has `outcome` (`written`, `invalid`,
`push_failed` or a refusal), `package` {spec_dir, spec_id, spec_name,
title, status, profile}, `branch`, `head`, `pushed`, `decisions`,
`escalated`, `remaining_scopes` [{name, summary, text}] and
`failing_rules`. `speca --version` prints `speca v<major>.<minor>.<patch>`
followed by build details.

## Requirements

### Items

`POST /api/v1/items` {workspace, kind, title, text, plan, plan_approval}
creates an item numbered across the install, owned by the caller, in state
`new`, on a workspace that allows items and has a spec root; `plan` (default
true) starts planning at once, `plan_approval` (default true) says whether
the plan waits for a person. Kinds are `feature`, `defect` and `change`.
Every member reads every item (`GET /api/v1/items`, `/items/<n>`,
`/items/<n>/thread`); the owner and Admins pause, resume, abandon and plan
it, and an Admin reassigns an item no session is running for. States are
`new`, `planning`, `ready`, `implementing`, `reviewing`, `landing`,
`verifying`, `publishing`, `done` and `abandoned`; `hold` is `paused` or
`taken_over` on an item in any state before `done`, and a held item starts
no session. Notes on an item (`POST /api/v1/items/<n>/notes`) reach its
next session. Item changes publish `item.` events every member sees.

### Other sources

An item can be imported from an issue of the workspace's hub (its title and
body become the item's), created from a package already `active` on the
default branch (state `ready` at once, no planning), or promoted from a
task the caller owns (`POST /api/v1/tasks/<n>/promote`), the task's
conversation becoming the item's text.

### Spec in the workspace

Registration and recheck record whether the default branch has a spec root
(`.specs/`) and the version `speca --version` reports in the workspace's
image. Creating an item on a workspace without a spec root answers `409`
"initialise spec first". Before each item session Outpost reads the version
again in the session's container; outside `>= 1.6.3, < 2.0`, or with no
`speca`, it starts no agent, returns the item to where it was and records "spec
<found> is not supported; supported: >= 1.6.3, < 2.0" on the item and the
workspace.

### Planning

Planning reserves the package number, clones the item's branch
(`item-<n>`, on the fork `<slug>--i<n>` on Parley), and runs the planner,
claude-code with the workspace's planner model in mode full, on the
prompt `/af-spec <item text file> --unattended --number <NN> --no-activate
--result <file>`. Outpost then checks the pushed head itself with `speca
<NN> --validate`. A session that leaves no package raises the decision
`session_failed` (retry, abandon, take_over). Remaining scopes become new
items owned by the same person, waiting until someone plans them.

### Review and the plan decision

A reviewer session with a fresh context reads the package against the
item's text and answers `agree` or `object` with findings; findings go back
to the planner as `--findings`, at most 3 review rounds. Then Outpost asks
the owner `plan`, showing the package, the draft change, the files the
package expects to touch and the protected paths those files select:
`approve` activates the package on the item's branch and the item is
`ready`; `revise` revises it with the comment as a person's finding;
`abandon` ends it. With `plan_approval` false an item whose reviewer agrees
goes on to `ready` without asking; a reviewer still objecting after 3 rounds
always asks.

### CLI and MCP

`outpost items create|list|show|plan|pause|resume|abandon|reassign|note|
thread`, `outpost items import`, `outpost tasks promote` and the MCP tools
`create_item`, `list_items` and `get_item` call these endpoints.

End-to-end: a member creates an item from text; the planner writes a
package; the reviewer agrees; the owner approves `plan` through the API;
the package is active on the item's branch and the item is `ready`. And: an
issue imported with `plan_approval` false is planned and reviewed and
becomes `ready` without a decision.

## Design Decisions

1. Items are numbered across the install, like tasks; an item's ref in
   decisions and notes (`08`, `10`) is its number as a decimal string.
2. Item sessions are one-shot: a container per session on the item's
   volume `outpost-item-<n>`, one turn of claude-code with the workspace's
   role model, closed after its result; they run in mode `full`, as the
   PRD sets items' default.
3. The next step is decided from the store and the hub: the result file
   only says which package to look at; Outpost fetches the pushed head and
   runs `speca <NN> --validate` there itself.
4. The item text is written to `/outpost/home/.outpost/item-<n>.md`,
   outside the repository, so `af-spec`'s clean-tree refusal never fires.
5. The reviewer answers one JSON object `{"verdict": "agree"|"object",
   "findings": [{"text", "criterion"?, "task"?}]}`; an answer that cannot
   be read is one retry, then `session_failed`.
6. Protected paths selected by the touched files are the workspace's
   `protected_paths` (`04`, which include a Parley hub's rules) whose glob
   matches a file a task touches, so no hub call is needed.
7. The draft change is a Parley draft change or a GitHub draft pull
   request from the item's branch to the default branch; plain Git has
   none and the decision shows the branch.
8. `item.` events are visible to every member, because every member reads
   every item.
9. Tests run a fake `speca` and a fake planner and reviewer, both built by
   `agenttest`; a test behind the build tag `realspec` runs the real
   `speca` where it is installed.
10. The spec version is parsed by `internal/specver`, which workspaces and
   items both import; only the first line of `speca --version` counts.
11. `retry` of `session_failed` reruns the step that failed (planner,
   reviewer or activation); `give-back` reviews a valid package found on the
   pushed head and plans again only when there is none.
12. Item sessions run the workspace's role model when its provider is
   absent or `anthropic`, else claude-code's default model, with a notice.
13. Items run in `full` only in this release: the guard of `09` works per
   task (`/tasks/<n>/guard`), so an item's `mode` is stored and accepts
   `full` alone until a later package gives items a guard.
14. Promotion lives in `internal/items`, which imports `internal/tasks`, so
   no import cycle runs through `internal/asks`.
15. A planner session the spec check refuses moves the item back to `new`
   through the event `refused` of `items.Next`; a refused reviewer, revision
   or activation session leaves the item `planning` with a `session_failed`
   decision, so an approved package is never dropped.
16. The agent never holds the hub's credentials: Outpost pushes the item's
   branch itself, in its own exec, after the agent ends, and validates a
   fresh worktree of what it fetched back.
17. A person's `revise` resets the review rounds: the owner's answer starts a
   new run of at most 3 reviews.

## Dependencies

- `03`: `accounts.Resolve` for the owner's claude-code account.
- `04`: workspaces, `protected_paths`, the hub and its issues.
- `05`: the engine, the agent driver and the fake agent.
- `06`: `events.Publish`, `RegisterVisibility` and MCP tools.
- `08`: `decisions.Create` and `OnAnswer` for `plan` and `session_failed`.
- `10`: `internal/notes` with subject `item`.

## Verified External API

- `speca --version` prints `speca v1.6.3-143-g08af364 (commit 08af364,
  built 2026-12-18T14:26:28Z)` here (read on this machine).
- `af-spec`'s unattended mode, its flags and its result file: read from the
  skill's `references/unattended.md`.
- Parley `POST /api/v1/workspaces/{slug}/changes` {source: {workspace_slug,
  branch}, target_branch, title, intent, draft}: read in Parley's
  `docs/api.md`.
- **unverified**: GitHub `POST /repos/{owner}/{repo}/pulls` {title, head,
  base, body, draft} and `GET /repos/{owner}/{repo}/issues/{number}`;
  Parley `GET /api/v1/workspaces/{slug}/issues/{number}`.

## Glossary

- **item**: a unit of autonomous work with a number, kind, state, owner and
  thread.
- **hold**: `paused` or `taken_over`, keeping an item where it is.
- **planner** / **reviewer**: the two roles of an item's planning sessions.
- **plan decision**: the typed decision `plan` (approve, revise, abandon).

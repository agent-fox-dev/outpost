---
spec_id: "10"
spec_name: "sharing_driving_and_take_over"
title: "Share tasks with watchers and drivers, take notes and comments, and take over a task"
status: "archived"
created_at: "2026-12-19T17:51:11Z"
intent_hash: "454124597ed597822140fbfeb196e056a878df4e7c534b0bb600bcc082599ac7"
contract_hash:
  requirements.json: "c804dab123685096d78f9743afb86c3fb97a23b5b69b105fa94ea034ff59ba06"
  tasks.json: "89fdc11d34f0fcc9e7eccb887ef417b7462da79f7fcd48cbfffdbc420427368b"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---

# Share tasks with watchers and drivers, take notes and comments, and take over a task

## Intent

A task belongs to one person, but the work often needs others: someone to
watch it, someone to drive it while its owner is away, someone to leave a
note for the next session or comment on a line of the diff, and sometimes
someone to take the branch and finish it by hand. This package gives every
task general access and per-person Watcher and Driver grants, lets Drivers
move the task on their own agent account, delivers notes to the next
session and diff comments to the agent as findings, lets a person take
over a task and give it back, and lets people be brought in with an
@mention.

## Goals

- A Watcher sees the task, its transcript, diff, previews, status and
  thread; a Driver also sends messages, notes and diff comments, answers
  the task's requests and decisions, stops the agent, opens the terminal
  and takes over.
- A Driver's turn runs on the Driver's own agent account, else a team key,
  else the call answers `409` "connect an account for <agent>"; the transcript records
  who started each turn and which account it ran on.
- Only the owner changes access, mode and idle timeout.
- Take over ends the session, holds the task and returns the branch to push
  to; resume gives the task back to an agent starting from what was pushed.

## Non-goals

- Items' access, notes and take-over: `11`–`13` use this package's access
  rules, notes and take-over functions for items, and refuse taking over a
  landed item there.
- The web UI's rendering of the diff and thread: `16`.

## Background

Packages `05`–`09` give tasks private to their owner (`404` "task not
found" to anyone else), the runner and messages (`tasks.Send`), the event
stream with per-type visibility, sleep and wake with previews and the
terminal, requests and decisions with their addressee, the inbox with
`asks.RegisterInboxSection`, notifications through `notify.Notify`, and the
permission mode. `accounts.Resolve(ctx, db, memberID, agent)` (`03`) picks
a member's own account, else a team key, else `ErrNoAccount`.

## Requirements

### Access

A task has general access `private` (default), `team_watch` or
`team_drive`, and per-member grants `watcher` or `driver`. A member's role
on a task is `owner` for its owner, else the higher of their grant and the
general access (`watcher` for `team_watch`, `driver` for `team_drive`),
else none. With no role a task answers `404` "task not found". A Watcher
reads the task, its transcript, queued messages, diff, thread, services,
previews and its event stream; `GET /api/v1/tasks?shared=true` lists the
tasks the caller has a role on but does not own. Only the owner changes
access, grants, mode and idle timeout, archives and retries;
a Watcher or Driver trying answers `403` "only the owner can change this".

### Driving

A Driver sends and withdraws their own messages, steers, sends notes and
diff comments, answers the task's requests and decisions addressed to its
owner, stops the running turn, opens the terminal, reruns setup and takes
over. A turn started by a Driver's message runs on the Driver's agent
account for the task's agent, else a team key; with neither the message
answers `409` "connect an account for <agent>" and nothing is queued. The owner's Git
credentials and personal secrets stay in use. Each turn appends an event
`turn` {by, account: {id, kind, team}}. Removing a member's drive access
cancels their queued messages; a turn already running finishes. Stop ends
the running turn and answers once it has ended, appends "stopped by <username>" and leaves queued
messages queued until the next message is sent.

### Notes, diff and comments

A note (`POST /api/v1/tasks/<n>/notes`) never interrupts a running
session, and wakes an asleep task: it is delivered when the task's next session starts (start, wake,
retry, restart or resume), as the first turn, a message by `outpost` that
begins "Notes for this session; follow them:" and lists each pending note
with its author. `GET /api/v1/tasks/<n>/diff` answers the branch's changes
against the base branch, committed and not, live while the task is awake
and from the snapshot taken when it fell asleep or was held. A diff
comment (`POST /api/v1/tasks/<n>/comments` {path, line, text}) reaches the
agent as a queued message by its author, "Review comment on
<path>:<line>: <text>". `GET /api/v1/tasks/<n>/thread` lists notes,
comments and mentions, oldest first.

### Take over and resume

`POST /api/v1/tasks/<n>/takeover` by a Driver or the owner, with no turn
running (`409` "a turn is running; stop it first" otherwise; `outpost tasks
takeover --stop` stops it first), commits uncommitted changes as "wip: taken
over by <username>" with the caller as author, pushes the branch to the
task's remote (a failed push changes nothing), stops the session as sleep does,
sets the task `held` by the caller and answers {branch, remote, head}.
While held, messages are queued and not delivered. `POST .../resume` by
the holder, the owner or a Driver fetches the branch, resets the
repository to its head, appends "resumed by <username> at <sha7>" and
starts the next session. Taking over an archived task answers `409` "task
is archived"; resuming a task that is not held `409` "task is not held".

### Mentions and CLI

`@<username>` of a member in a message, note or comment adds the task to
that member's `mentions` inbox section and notifies them (type `mention`).
A mentioned member with no role makes a request to the owner, "Grant
<username> watch access to task <n>?", whose `yes` grants `watcher` and
then delivers the mention. The CLI adds `tasks share`, `grant`, `ungrant`,
`note`, `diff`, `comment`, `thread`, `stop`, `takeover`, `resume`, and
`outpost tasks list --shared`.

End-to-end: an owner shares a task with a Driver, whose message runs on the
Driver's account and is recorded so; the Driver leaves a note that the next
session follows; the Driver takes over, pushes a commit and resumes, and
the agent continues from that commit.

## Design Decisions

1. Roles are checked by one function, `tasks.Role(ctx, q, n, userID)`,
   used by every task route and by later packages, so access is decided in
   one place.
2. A claude-code turn whose account differs from the running process's
   restarts the agent with `--resume` and the other credential between
   turns; a steered message joins the running turn on its account.
3. Notes are stored against a subject (`task` <n> or `item` <ref>), so
   items use the same notes in `11`–`13`.
4. A held task counts as not awake and shows `Needs you` to its holder and
   `Waiting on <holder>` to others.
5. The diff is `git diff` of the merge base with the base branch against
   the working tree, plus untracked files, cut at 1 MiB with `truncated`.
6. A comment is sent to the agent at once (queued behind a running turn),
   because the PRD sends diff comments to the agent as findings; a note
   waits for the next session.
7. Requests and decisions of a task may be answered by its Drivers as well
   as their addressee, except an `approval`, which only its named approver
   answers.
8. Takeover refuses while a turn runs, and builds its wip commit off to
   the side (`git commit-tree`), moving the branch only after the push
   succeeds, so that a failed push changes nothing.
9. Mentions live in their own package, `internal/mentions`, fed by a hook
   `tasks.OnText` that runs once for each message, note and comment a person
   writes (not for the comment's message, nor for outpost's), which keeps
   `internal/tasks` from importing `internal/asks`.
10. Notes, answers to requests and decisions, and outpost's own messages run
   on the owner's account; only the messages and comments a Driver sends
   run on the Driver's.
11. Only the owner's and Drivers' event streams keep a task awake; a
   Watcher's stream and requests do not, so a forgotten tab cannot hold a
   task awake.
12. Outpost's own takeover push is plain and skips git's hooks
   (`--no-verify`): it acts for the person, and a rejected push changes
   nothing.
13. A session start is a start of the agent process (start, wake, retry,
   resume, a relaunch after a server restart); relaunching between turns
   for another member's account is not one, so notes wait for the next.

## Dependencies

- `03`: `accounts.Resolve`; `05`–`09` as above.

## Verified External API

None beyond the packages above.

## Glossary

- **role**: owner, driver, watcher or none, a member's standing on a task.
- **note**: an instruction for the task's next session.
- **comment**: a remark on a line of the diff, sent to the agent at once.
- **held**: the state of a task taken over by a person.

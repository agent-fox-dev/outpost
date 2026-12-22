# Tasks

A task is one agent session, Claude Code or Codex, on a branch of a
workspace. It runs in a container of its own on the branch `outpost/<n>`,
with its owner's agent account and secrets, and keeps a transcript of
everything the agent said and did. A task is its owner's until they share it;
it can be driven by others, taken over by a person, and handed to another
member.

- [Quick start](#quick-start)
- [Creating a task](#creating-a-task)
- [The repository's scripts](#the-repositorys-scripts)
- [States](#states)
- [Messages](#messages)
- [The transcript](#the-transcript)
- [Sleep and wake](#sleep-and-wake)
- [Check-ins and CI waits](#check-ins-and-ci-waits)
- [Services and previews](#services-and-previews)
- [The terminal](#the-terminal)
- [Archiving](#archiving)
- [Sharing and roles](#sharing-and-roles)
- [Driving](#driving)
- [Notes, the diff, comments and the thread](#notes-the-diff-comments-and-the-thread)
- [Take over and resume](#take-over-and-resume)
- [Mentions](#mentions)
- [Handing a task to someone](#handing-a-task-to-someone)
- [Spawning a child](#spawning-a-child)
- [Status](#status)

## Quick start

```sh
outpost tasks create --workspace app --agent claude-code --model sonnet \
  --prompt "Add a retry to the upload client"
outpost tasks list
outpost tasks transcript 7
outpost tasks send 7 "Also cover the timeout case"
outpost tasks diff 7
outpost tasks share 7 --general team_watch
outpost tasks archive 7
```

`outpost tasks create` reads the prompt from `--prompt`, else from standard
input. Reading tasks needs the token scope `tasks:read`; creating and driving
them `tasks:drive`.

## Creating a task

A task takes a workspace, an agent (`claude-code` or `codex`), a model (1 to
128 characters) and a prompt (1 to 100000 bytes). Optional:

- `--base`, the branch to start from (default the workspace's default branch);
- `--title`, 1 to 200 characters (default the prompt's first non-blank line);
- `--mode`, `auto` or `full` (see
  [Sandbox and credentials](sandbox-and-credentials.md#permission-modes));
- `--for <member>`, to create it for someone else (see
  [Handing a task to someone](#handing-a-task-to-someone)).

The task starts at once unless the team already runs `--max-awake` tasks.
Nothing is created when the workspace is unknown, the base branch does not
exist on the hub, the hub does not answer, or the member has no account for
the agent (409 `connect an account for <agent>`). Task numbers are one sequence
per server.

## The repository's scripts

A repository prepares its sessions with files under `.agents/`:

- **`.agents/setup`** runs once, on a new volume: install tools, fetch
  dependencies. It gets no secrets and no network proxy.
- **`.agents/resume`** runs on every start, after setup on the first: start
  what a session needs. It gets the session's secrets.
- **`.agents/services.yaml`** declares long-running processes:

  ```yaml
  services:
    - name: web          # ^[a-z0-9-]{1,32}$
      command: npm run dev
      port: 5173         # optional, 1 to 65535
  ```

  Each command runs in the background in the repository after
  `.agents/resume`, its output in `~/.outpost/services/<name>.log`; the start
  waits up to 5 seconds for the declared ports. A file that breaks a rule
  starts none, with the notice `services.yaml: <problem>`.

A script that exits non-zero shows in the task's `scripts` and the transcript,
with its last 200 lines, and the task goes on. `outpost tasks setup <n>` runs
setup again in the running container.

## States

| State | Meaning |
|---|---|
| `queued` | Waiting for a place under `--max-awake`; starts lowest number first |
| `starting` | The container is starting |
| `working` | The agent is in a turn |
| `idle` | The turn ended; the next message starts one |
| `asleep` | The container is gone, the volume kept |
| `offered` | Made for someone who has not accepted yet |
| `failed` | The start failed: the image, the container, the clone or the checkout |
| `archived` | Finished |

A failed task is started again with `outpost tasks retry <n>`.

## Messages

`outpost tasks send <n> <text>` sends the agent a message (1 to 100000
bytes). To an idle task it starts a turn at once; to a busy one it is queued
and delivered in order, one per turn. With `--steer`, a message to a working
Claude Code agent is written to it during the turn; Codex takes messages only
between turns.

A queued message can be withdrawn: `outpost tasks withdraw <n> <message id>`.
A failed task refuses messages until it is retried, an archived one always.

## The transcript

`outpost tasks transcript <n> [--after <seq>] [--limit N]` reads the
transcript, 200 events a page by default. Each event has a `seq`, a time, a
kind and an author:

| Kind | Holds |
|---|---|
| `user` | A message, with its mode |
| `agent` | The agent's text |
| `tool` | A tool call, or its result (cut to 65536 bytes) |
| `result` | A turn's end: error or not, duration |
| `script` | A script's exit code and output tail |
| `notice` | What Outpost tells the reader: woken, asleep, restarted, refused |
| `guard` | A risky action and what was decided |
| `turn` | Who ran a turn and on which account |

The session goes on, and its transcript grows, with nobody connected. Follow
it live with `outpost events --task <n>` or in the web UI.

## Sleep and wake

An idle task falls asleep once all of these hold:

- its last turn ended `idle_timeout_m` minutes ago (5, 10, 15 or 30;
  default 5; change it with `outpost tasks set <n> --idle-timeout 15`);
- no person acted on it for 15 minutes;
- no stream, preview, terminal or script holds it.

Sleeping stops the agent, removes the container, keeps the volume and frees
its place. A message, a preview request, the terminal, a due check-in or a CI
result wakes it: `.agents/resume` and the services run again, and what woke it
is delivered. The conversation continues where it was.

## Check-ins and CI waits

A check-in sends the agent `Check-in: <note>` later, once or repeatedly:

```sh
outpost tasks checkin 7 --in 60 --note "Is the migration finished?"
outpost tasks checkin 7 --at 2026-12-23T09:00:00Z --every 120 --note "Report progress"
outpost tasks checkins 7
outpost tasks uncheckin 7 <id>
```

A check-in is at most 7 days ahead, repeats every 5 minutes or more until
`--until` (at most 7 days), and its note is 1 to 2000 characters. A check-in
that fell due while the server was down is delivered at its start. Archiving
cancels them.

A CI wait tells the agent when the hub's checks on a ref finish:

```sh
outpost tasks wait-ci 7 outpost/7
```

Outpost asks the hub every minute. When every check completed, the agent
receives `CI for <ref> at <sha7>: passed|failed` and one line per check; after
60 minutes, `No CI result for <ref> at <sha7> after 60 minutes`. A newer push
to the ref moves the wait to the new head. Plain Git has no CI.

## Services and previews

`outpost tasks services <n>` lists the declared services and whether each is
running. `outpost tasks preview <n> <port>` makes a preview link for a
service's port, valid 8 hours:

```sh
outpost tasks preview 7 5173
# http://localhost:8080/p/<ticket>/
```

Every request under the link, without a credential, goes to that port in the
task's container. It keeps the task awake and wakes it when asleep. A port no
service declares is refused. The link stops working when the task is
archived, or when its member leaves the team or loses their role on the task.
A preview page runs sandboxed in the browser, with an origin of its own, so it
cannot read the web UI's key.

## The terminal

`outpost tasks terminal <n>` opens a login shell in the task's container, in
the repository, with the session's secrets. It needs a terminal on standard
input, follows its size and exits when the shell does. It wakes an asleep task.
In the web UI the Terminal tab does the same.

## Archiving

`outpost tasks archive <n>` stops the container, cancels queued messages,
check-ins, requests and decisions, and keeps the volume. The task and its
transcript stay readable. The volume is deleted 30 days after archiving.

## Sharing and roles

Each member has one role on each task: **owner** for its owner, else the
higher of a grant and the task's general access, else none. A member with no
role is answered 404, as if the task did not exist.

| Role | May |
|---|---|
| Watcher | Read the task, transcript, messages, diff, thread, services, check-ins, previews and events |
| Driver | Also send and withdraw their own messages, send notes and diff comments, answer the task's requests and decisions addressed to the owner, stop the agent, open the terminal, rerun setup, schedule check-ins and CI waits, take over |
| Owner | Also change access, grants, mode and idle timeout, archive, retry, withdraw anyone's message, offer the task |

```sh
outpost tasks share 7 --general team_watch      # private, team_watch or team_drive
outpost tasks grant 7 ada --role driver
outpost tasks ungrant 7 ada
outpost tasks list --shared                     # tasks shared with you
```

A member who loses drive access has their queued messages cancelled. A
watcher's stream and preview requests neither wake the task nor keep it awake.

## Driving

A driver's message or comment runs its turn on the driver's own account for
the agent, else on a team key, else is refused with 409 `connect an account
for <agent>`. The owner's turns and Outpost's own run on the owner's account.
Each turn records a `turn` event naming who ran it and on which account.

`outpost tasks stop <n>` stops the running turn; the transcript notes
`stopped by <username>`.

## Notes, the diff, comments and the thread

- **Notes** are for the task's next session: `outpost tasks note <n> <text>`
  (1 to 10000 characters). When a session starts, its pending notes go to the
  agent first, as one message headed `Notes for this session; follow them:`.
  A note to an asleep task wakes it.
- **The diff**, `outpost tasks diff <n>`, is live from the container while the
  task is idle or working, else the snapshot taken when it last slept, was
  taken over or archived. The patch is cut at 1 MiB.
- **Comments** review a line: `outpost tasks comment <n> src/app.go:42 "Handle
  the nil case"` stores the comment and sends the agent `Review comment on
  <path>:<line>: <text>`.
- **The thread**, `outpost tasks thread <n>`, lists the notes, comments and
  mentions, oldest first.

## Take over and resume

A person takes over to work on the branch themselves:

```sh
outpost tasks takeover 7 --stop
# git push <remote> HEAD:outpost/7
```

Taking over commits the working tree as `wip: taken over by <username>` (when
it has changes), pushes the branch (no force), ends the session and holds the
task for the caller. A running turn must be stopped first (`--stop` does it).
While held, messages queue and nothing wakes the task.

`outpost tasks resume 7`, by the holder, the owner or a driver, queues the
task; its next session starts from the branch's head on the remote and notes
`resumed by <username> at <sha7>`.

## Mentions

`@<username>` in a message, note or comment mentions that member once per
text. A member with a role on the task gets an entry in their inbox's
mentions and a `mention` notification. For a member with no role, the owner
is asked `Grant <username> watch access to task <n>?`: yes grants watch access
and delivers the mention, no drops it.

## Handing a task to someone

- **Offer.** The owner offers a task: `outpost tasks offer <n> <member>`. The
  receiver gets the request `Accept task <n> '<title>' from <username>?` in
  their inbox. Yes makes them the owner: the previous owner keeps a driver
  grant, open requests and decisions move to the new owner, and open child
  tasks and items the previous owner holds are offered on. The next turn runs
  on the new owner's account and secrets, and commits carry their name. No,
  or `outpost offers withdraw <id>`, leaves the owner as it was.
- **For someone.** `outpost tasks create --for <member>` creates the task,
  owned by its creator, and offers it in the same step. It waits in state
  `offered` and starts on the receiver's account once they accept; declined
  or withdrawn, it is archived.
- **Reassign.** An Admin gives the task of a member who left the team to
  another member: `outpost tasks reassign <n> <member>`. It takes effect at
  the next turn, and refuses while a turn is running or while the owner is
  still a member (offer it instead).

Every offer, accept, decline, withdraw and reassign is audited.

## Spawning a child

A running task's agent can start a child with the MCP tool `spawn_task`
`{number, brief, workspace?, agent?, model?, mode?}`:

- The child starts at the head the parent pushed, which must hold a commit
  the base branch does not (409 `push a starting commit first`).
- On a workspace with a spec root the child is a work item of kind `change`
  planning the brief; otherwise it is a task with the brief as its prompt.
  The workspace must be of the same repository.
- The child is owned by the parent's owner. Under an `auto` parent a child
  task runs `auto`, and a Codex child or any item is refused.
- A spawned task cannot spawn, and only a task's own session can.
- The child's first result goes to the parent as a message: `Result of task
  <m>: <the agent's last text>`, or `Result of item <m>: ready|done|abandoned`.
- The team may spawn `--spawns-per-day` children a UTC day (default 50); past
  it, 429 `spawn limit reached; resets at <next UTC midnight>`.

## Status

Every task shows its `status` for the reader:

| Status | When |
|---|---|
| `Finished` | Archived |
| `Failed` | Failed |
| `Needs you` | An open request or decision of the task is addressed to you, or you hold it after a take-over |
| `Waiting on <username>` | The oldest open one is addressed to someone else, or someone else holds it |
| `Queued` | Queued |
| `Working` | Starting or working |
| `Idle` | Otherwise |

---
spec_id: "08"
spec_name: "requests_decisions_and_notifications"
title: "Ask people for answers and decisions, show who is needed, and notify them"
status: "archived"
created_at: "2026-12-19T17:32:36Z"
intent_hash: "85651c5a8b1976a7351f6f48a3983ea2c2ee8aa661a25649a0cb63b4980beca3"
contract_hash:
  requirements.json: "82cf02ddd55a501b4cb7ece49a8929aff19360315b4721239a600d0ef0b46315"
  tasks.json: "74a5f11931a8fda2a181142166307779949dc26a276e25cd992240337aa8b25f"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---

# Ask people for answers and decisions, show who is needed, and notify them

## Intent

Agents and the item engine stop when they need a person, so a person has
to learn at once that they are needed, see everything waiting for them in
one place, and answer it in one call; and nothing may decide on a person's
behalf. This package gives every task one status that says who is needed,
lets an agent ask a person through `request_human`, gives the item engine
typed decisions with fixed options that only a person can answer, collects
both in each member's "needs you" list, and notifies members through the
web UI's browser notifications, their own webhooks and the server's notify
command.

## Goals

- Every task shows one status: `Working`, `Needs you`, `Waiting on
  <username>`, `Queued`, `Failed`, `Finished`, `Idle` (and `Verified`, which
  `13` sets for items).
- An agent asks a person and receives the answer as its next turn, even
  when its container slept meanwhile.
- A decision waits until a person answers it, is answered once, and is
  never answered by an agent, an agent's token or a timeout.
- A member sees everything addressed to them, oldest first, and what they
  wait on from others.
- A member's webhook and the notify command are tried 3 times over 10
  minutes and never hold up work.

## Non-goals

- Producing decisions: the item engine (`11`–`14`) creates them through
  `decisions.Create` and acts on answers through `decisions.OnAnswer`.
  Here they are created by tests and by nothing else.
- Drivers answering requests and decisions, @mentions and unread threads:
  `10` and `11` add them to the inbox through `asks.RegisterInboxSection`.
- Showing notifications in the browser: `16` reads the notification events
  this package publishes.

## Background

Packages `02`–`07` give the team and its scopes (`decisions:answer` is
registered), the audit log, workspaces whose recheck turns them `red` or
`held`, tasks with states `queued`, `starting`, `working`, `idle`,
`asleep`, `failed`, `archived`, messages authored by people or by
`outpost` and `tasks.Wake`, the event stream with `events.Publish` and
per-type visibility, MCP tools through `mcp.Register`, and session tokens
limited to their task.

## Requirements

### Status

Each task view carries `status` for the caller: `Failed` when failed;
`Needs you` when an open request or decision of the task is addressed to
the caller; `Waiting on <name>` when one is addressed to someone else
(the oldest one's addressee); `Queued` when queued; `Working` when
starting or working; `Finished` when archived; else `Idle`.

### Requests

An agent calls `request_human(kind, question, options, to)` through MCP
(`POST /api/v1/tasks/<n>/requests` with its session token): `kind` is
`question` (free answer), `choice` (one of `options`, 2 to 10) or
`confirm` (yes or no); `to` is a member's id or username, by default the
task's owner. When `to` is not a member, or is a member who cannot answer
for the task (here anyone but its owner), the request is addressed to the
owner and the transcript records a notice saying why. The call answers at
once with the request; the agent's turn goes on. The addressee answers
with `POST /api/v1/requests/<id>/answer`; the answer reaches the agent as
a queued message `Answer to "<question>": <answer>` by the answerer,
waking the task when asleep. Archiving a task cancels its open requests.

### Decisions

`decisions.Create` records a typed decision for a task or item with the
fixed options of its kind: `plan` (approve, revise, abandon), `blocked`
(revise, abandon), `review_disagreement` (side_with_reviewer,
side_with_implementer, abandon), `approval` (approve, reject, abandon),
`conflict` (retry, abandon), `policy` (adopt, recheck), `main_red`
(resume), `origin` (retry), `session_failed` and `session_limit` (retry,
abandon); `session_failed`, `session_limit`, `review_disagreement`,
`blocked` and `conflict` also offer `take_over`. `approval` is addressed
to the person the protected-path rule names; every other kind to the
owner. A decision is answered once, by its addressee, with one of its
options and an optional comment, through `POST /api/v1/decisions/<id>/answer`
with a person's credential; the answer is audited and handed to the
handler its kind registered. No timeout ever picks an option.

### The "needs you" list

`GET /api/v1/me/inbox` answers `needs_you`, the open requests and
decisions addressed to the caller, oldest first, and `waiting_on`, the
open ones of the caller's tasks and items addressed to others, each with
its addressee's name.

### Notifications

Each new request or decision addressed to a member, each answer to a
request of a member's task, each `workspace_red` and `workspace_held`, and
each check-in turn that ends in an error is a notification of that type to
its members. It is published as a `notification.<type>` event visible to its
addressee, which the web UI turns into a browser notification when the
member enabled that type; and posted to the member's webhook when they set
one and enabled the type. The server's notify command (`--notify-command`,
`OUTPOST_NOTIFY_COMMAND`) runs for `workspace_red`, `workspace_held` and
each new decision, with the notification as JSON on standard input. A
webhook or command that fails is retried 3 times, 1, 3 and 6 minutes after
the failure before it, then logged; delivery never blocks the work.

### CLI

`outpost inbox`, `outpost answer <request id> <answer>`,
`outpost decide <decision id> <option> [--comment]`,
`outpost decisions show <id>` and `outpost notifications show|set`.

End-to-end: an agent asks the owner a question, the task sleeps, the
owner sees it in "needs you" and answers it from the CLI, and the agent
resumes with the answer; and a decision created for the task is answered
once by the owner, refused to an agent's token, and the member's webhook
receives it.

## Design Decisions

1. A person's credential is a member's API key, which their own sign-in
   issued, or their PAT with `decisions:answer`; a session token (an
   agent's) and the bootstrap admin token are not, and answer `403`. The
   MVP PRD's "API key answers 403" reads apikit's service keys; in Outpost
   every API key belongs to a person.
2. `request_human` returns at once and the answer arrives as a message, so
   an agent never holds a container awake waiting for a person.
3. Requests and decisions share one table, `outpost_asks`, so the inbox,
   the status and the notifications treat them alike; a decision's options
   come from its kind and cannot be given by its creator.
4. A notification is a row delivered by a worker with retries, so a slow
   webhook or command cannot slow the change that caused it.
5. Webhook bodies are signed with HMAC-SHA256 under a secret Outpost
   generates when the URL is set and shows once
   (`X-Outpost-Signature: sha256=<hex>`).
6. `MCP` gets `request_human` only; answering requests and decisions is
   never an MCP tool: package `06` refuses decision routes, and this
   package makes the registry refuse any path ending in `/answer`.
7. A status's precedence is Finished, Failed, Needs you, Waiting on,
   Queued, Working, Idle; an asleep task is Idle.
8. Answering a request needs `tasks:drive` and answering a decision
   `decisions:answer`; both refuse the bootstrap admin token ("only a
   person can answer"), and package `06` refuses session tokens.
9. An answer reaches the agent through `tasks.Send`, package `05`'s message
   rules with any author, of which `07`'s `tasks.SendSystem` becomes the
   case with author `outpost`.
10. A failed delivery is tried again 1, 3 and 6 minutes after the attempt
    before (at +1, +4 and +10 minutes), then marked failed and logged.
11. The notify command runs once per event, not once per member, with the
    event's JSON (no member) as one line on standard input.
12. Archiving a task cancels its open requests and decisions; a cancelled
    decision calls no handler, so no option is ever picked for a person.
13. A webhook's HMAC key is the bytes of the 64-character hex secret as
    shown, so a receiver uses the string it was given.
14. Times of asks, notifications and deliveries come from the clock the
    server puts in each request's context (`internal/clock`), so tests
    drive them like package `07`'s rules.
15. `internal/tasks` reaches this package only through hooks it offers
    (`tasks.OnArchive`, `tasks.SetStatus`), which `internal/asks` registers,
    so the two packages do not import each other.

## Dependencies

- `02`–`07` as above; this package changes `internal/tasks`,
  `internal/workspaces`, `internal/events` and `internal/mcp`.

## Verified External API

None beyond the packages above; the webhook and the notify command are
Outpost's own contracts.

## Glossary

- **request**: a question an agent asks a person through `request_human`.
- **decision**: a typed question with fixed options that only a person
  answers.
- **ask**: a request or a decision.
- **addressee**: the member an ask is addressed to.

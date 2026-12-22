# Requests, decisions and notifications

Agents and Outpost reach people in two ways. A **request** is an agent's
question: it asks and goes on working. A **decision** is a choice that is a
person's to make: work waits for it, and no timer ever makes it. Both arrive
in the addressee's inbox and as notifications.

- [Quick start](#quick-start)
- [Requests](#requests)
- [Decisions](#decisions)
- [The inbox](#the-inbox)
- [Notifications](#notifications)
- [Webhooks](#webhooks)
- [The notify command](#the-notify-command)

## Quick start

```sh
outpost inbox                                  # what needs you, and what you wait on
outpost answer <request id> "Use the v2 endpoint"
outpost decide <decision id> approve --comment "Ship it"
outpost decisions show <decision id>
outpost notifications set --webhook https://hooks.example.com/outpost --types decision,item_done
```

## Requests

An agent asks with the MCP tool `request_human` (or `POST
/api/v1/tasks/{n}/requests`). A request has a kind:

| Kind | Answer |
|---|---|
| `question` | Free text, 1 to 10000 characters |
| `choice` | One of 2 to 10 distinct options |
| `confirm` | `yes` or `no` |

It goes to the task's owner, or to the member it names when that member may
answer for the task; anyone else is replaced by the owner, with a notice. The
question is 1 to 2000 characters, and the transcript notes `asked <username>:
<question>`.

The addressee answers with `outpost answer <id> <answer>`. The answer reaches
the task as a queued message, `Answer to "<question>": <answer>`, from the
answerer, and wakes it when asleep. Only a person answers: not the admin
token, not a session token. A driver may answer requests addressed to the
owner.

## Decisions

Outpost asks for a decision where a person must choose: approving a plan, a
blocked path, a disagreement with the reviewer, a protected path's approval, a
landing conflict, a failed session, a hub policy, an unhealthy default branch,
an origin it cannot update, and a recorded rule.
[Work items](work-items.md#decisions-an-item-can-ask) lists them with their
options.

`outpost decide <id> <option> [--comment <text>]` answers once; the answer is
audited and then acted on. A comment is at most 2000 characters. A token needs
the scope `decisions:answer`. `outpost decisions show <id>` shows a decision
to its addressee and its task's owner.

Both commands take `--record adr|steering|decision`, which turns the answer
into a rule of the repository; see
[Rules, the brief and issues](rules-brief-and-issues.md#rules).

Archiving a task cancels its open requests and decisions.

## The inbox

`outpost inbox` (`GET /api/v1/me/inbox`) has four sections:

- **Needs you**: the open requests and decisions addressed to you, oldest
  first.
- **Waiting on**: the open ones of your tasks addressed to someone else.
- **Mentions**: where someone named you with `@<username>`. Dismiss one with
  `DELETE /api/v1/me/mentions/{id}`.
- **Done**: your finished items, each with its change, commit and tokens.
  Remove an entry with `DELETE /api/v1/me/done/{id}`.

## Notifications

| Type | Sent to | Title |
|---|---|---|
| `request` | The addressee | `Task <n> asks you` |
| `decision` | The addressee | `Decision: <title>` |
| `answer` | The task's owner, when someone else answered | `<username> answered on task <n>` |
| `mention` | The member named | `<username> mentioned you on task <n>` |
| `workspace_red` | Every member | `Workspace <name> is red` |
| `workspace_held` | Every member | `Workspace <name> is held` |
| `checkin_failed` | The owner, when a check-in's turn ended in an error | `Check-in failed on task <n>` |
| `item_done` | The item's owner | `Item <n> is done` |
| `rule_failed` | The rule's author | `Rule <n> did not land` |
| `brief` | The member, daily | `Your brief for <date>` |

Each notification is an event `notification.<type>` `{id, type, title, body,
link, browser}` on the member's own event stream; the web UI shows it.
`outpost notifications show` and `set` change which types reach the browser
(all by default) with `--browser-on` and `--browser-off`.

## Webhooks

```sh
outpost notifications set --webhook https://hooks.example.com/outpost --types decision,item_done
outpost notifications set --no-webhook
```

A webhook without `--types` takes every type. Setting a new URL prints its
signing secret, 64 hex characters, once. Each notification of a type the
webhook takes is POSTed as JSON `{id, type, title, body, link, created_at}`
with the header `X-Outpost-Signature: sha256=<hex HMAC-SHA256 of the body,
keyed with the secret>`. A 2xx answer within 10 seconds is a delivery; a
failure is tried again 1, 3 and 6 minutes after the attempt before, then
logged.

To check a delivery, compute the HMAC of the raw body with the secret and
compare it with the header.

## The notify command

`outpost serve --notify-command <command>` runs the command with `sh -c` for
each `workspace_red`, `workspace_held` and `decision` event, with
`{event_id, type, title, body, link, created_at}` and a newline on standard
input. It is killed after 30 seconds and retried like a webhook. Nothing waits
for a delivery.

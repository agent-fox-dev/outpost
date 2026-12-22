---
spec_id: "15"
spec_name: "rules_brief_and_issues"
title: "Rules, brief and issues"
status: "archived"
created_at: "2026-12-19T18:26:55Z"
intent_hash: "2e9d4a3272ffb36155b0ba83d23cfce24f74f6de2e14138d5c4ff3a94a1868ba"
contract_hash:
  requirements.json: "96c2a8b960a8d3ec94161ff8133bbe406f1e1a6ee078a27cea43d38932317c5d"
  tasks.json: "0412de3158f2b2321ece32dc27ba3179d0c18858ff15029a253f229d61fdbc9c"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---

# Rules, brief and issues

## Intent

What people decide, and what the work did, flows back to where people look.
An answer a person marks for the record becomes a rule in the repository,
written as they approve it. Each member gets a daily brief of what finished,
what waits for them and what was spent, and can ask for it, or for the
team's numbers, at any time. An item imported from an issue keeps that issue
told: planned, done and closed, or reverted or abandoned.

## Goals

- An answer given with `record` is written as an ADR, a steering line or a
  file under `docs/decisions/`, through a change that lands only after its
  author approves the text.
- Each member who sets a time gets one brief a day at that time in their
  time zone; `outpost brief` and `outpost stats` give the same on demand.
- An item from an issue comments on it when its plan is approved, when it
  is done (closing it), and when it is reverted or abandoned.

## Non-goals

- Rewriting a rule with an agent: the text is Outpost's template, or the
  author's own words.
- The web UI (`16`) and GitLab (`17`).

## Background

`08` gives requests and decisions answered through
`POST /api/v1/requests/{id}/answer` and `POST /api/v1/decisions/{id}/answer`,
notifications with types, and fixed decision kinds in `internal/decisions`.
`11` imports items from issues (`issue {number, url}`) and plans them, `12`
and `13` land them, revert them and record the tokens of item sessions,
and `04`'s hubs read issues. Parley comments with
`POST .../issues/{n}/comments` {body} and closes with
`POST .../issues/{n}/close` {comment}, and abandons a change with
`POST .../changes/{n}/abandon`.

## Requirements

### Rules

An answer to a request or a decision may carry `record` {form: `adr`,
`steering` or `decision`}. Outpost then writes the rule from a template
(the question or decision title, the answer, the comment, who answered and
when) on a branch `rule-<n>` from the default branch of the task's or
item's workspace: an ADR at `docs/adr/<NNNN>-<slug>.md`, a line appended to
`.specs/steering.md`, or `docs/decisions/<YYYY-MM-DD>-<slug>.md`. It opens a
change where the hub has them and asks the answerer a `rule` decision
(approve, revise, discard) showing the text. `approve` reports the three
checks passed and lands the change; `revise` replaces the text with the
comment and asks again; `discard` abandons the change. The answer itself
takes effect at once, whatever happens to the rule.

### Brief

A member sets a brief time and time zone (`PATCH /api/v1/me/brief`); every
day at that time Outpost notifies them with type `brief`: what finished
(their tasks that finished a turn and their items done, landed, reverted or
abandoned), what waits for them (their needs-you list), and what was spent
(tokens of turns run on their accounts and of their items' sessions), over
the 24 hours before. `GET /api/v1/me/brief` answers the same now.

### Stats

`GET /api/v1/stats?workspace=&days=` (days 1 to 90, default 7) answers the
team's numbers: tasks created and finished, items created, done, abandoned
and reverted, landings, and tokens, in total and per member.

### Issues

An item with an issue comments on it when its plan is approved ("Outpost
item <n> plans this: <change or branch>"), closes it with a comment when the
item is done ("Done in <change>, commit <sha7>"), and comments when the item
is reverted ("Reverted: <reason>") or abandoned ("Abandoned by <username>").
A comment that fails is retried 3 times over 10 minutes and then recorded
as a notice on the item; it never blocks the item.

### CLI

`outpost decide <id> <option> --record <form>`, `outpost answer <id> <text>
--record <form>`, `outpost brief`, `outpost brief set --time HH:MM --tz
<zone>` and `outpost stats [<workspace>] [--days N]`.

End-to-end: a member answers a decision with `record decision`; a `rule`
decision shows the text; approve; the rule file is on the default branch.
And: an item imported from an issue is approved and later done; the issue
holds the two comments and is closed.

## Design Decisions

1. The rule's text is a template, not an agent's writing, so what lands is
   exactly what the author approved.
2. `<NNNN>` is the highest four-digit prefix under `docs/adr/` plus one;
   `<slug>` is the title lower-cased, runs of other characters than
   `a-z0-9` turned into one `-`, trimmed, cut to 60 characters.
3. A rule's change is Outpost's own: Outpost reports the three checks passed
   on it ("rule approved by <username>") and lands it as `13` lands; on
   plain Git it pushes the commit to the default branch.
4. The brief is off until a member sets a time; it is sent at most once per
   local day, and a server down at the time sends it when it starts again
   that day.
5. Tokens of interactive tasks are recorded per turn from the result's
   usage, against the account the turn ran on (`10`).
6. Issue comments go through the hub (`Hub.CommentIssue`,
   `Hub.CloseIssue`); GitHub closes with `PATCH .../issues/{n}`
   {state: closed} after the comment.
7. A rule changes documents only, so it lands outside package 13's order and
   health check, but never while an item of the workspace is landing.
8. A rule decision is addressed to whoever answered with record, which needs
   `decisions.New` to take `To` for kind `rule`; every other kind keeps
   package 08's rule.
9. A brief time a daylight-saving change skips is moved forward by the gap,
   and a repeated one takes its first occurrence (Go's `time.Date`).
10. Only a rule's author answers its rule decision: package 10's rule that a
   Driver may answer the owner's decisions does not apply to kind `rule`,
   since the rule lands under the author's name.
11. On plain Git a rule is merged into the default branch as package 13 merges
   items, so it lands after the default branch has moved.

## Dependencies

- `04`: hubs.
- `08`: answers, decisions and notifications.
- `10`: the account a turn ran on.
- `11`: items from issues and the plan decision.
- `12`: reporting checks and marking a change ready.
- `13`: landing, reverting and item tokens.
- `14`: the `items.OnState` hook.

## Verified External API

- Parley issue comments, close and change abandon: read in Parley's
  `docs/api.md`.
- **unverified**: GitHub `POST /repos/{o}/{r}/issues/{n}/comments` {body},
  `PATCH /repos/{o}/{r}/issues/{n}` {state: closed} and
  `PATCH /repos/{o}/{r}/pulls/{n}` {state: closed}.

## Glossary

- **rule**: a decision recorded in the repository.
- **brief**: a member's daily summary.

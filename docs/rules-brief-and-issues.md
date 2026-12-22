# Rules, the brief and issues

Four features that close loops around the work: an answer can become a rule
of the repository, each member can get a daily brief, the team's numbers are
one command away, and an item imported from an issue keeps that issue told.

- [Rules](#rules)
- [The daily brief](#the-daily-brief)
- [Stats](#stats)
- [Issue updates](#issue-updates)

## Rules

When an answer settles something agents should follow from now on, record it:

```sh
outpost decide <id> approve --comment "Use UTC everywhere" --record adr
outpost answer <id> "Prefer table-driven tests" --record steering
```

The form decides where the rule goes:

| Form | Written to |
|---|---|
| `adr` | `docs/adr/<NNNN>-<slug>.md`, the next free number, `Status: accepted`, the question as its context and the answer as its decision |
| `steering` | A line of `.specs/steering.md` |
| `decision` | `docs/decisions/<date>-<slug>.md` |

Outpost writes the rule in a one-shot container of the workspace's image,
commits it as `docs: record <form> <slug>` on the branch `rule-<id>`, opens a
change for review on Parley, GitHub and GitLab, and asks the answerer the
decision `Record rule: <title>` with the path and text:

- `approve` lands it: on plain Git as a merge Outpost pushes, elsewhere by
  reporting Outpost's three checks passed and landing the change. A landing
  that fails leaves the rule `approved` and notifies its author
  (`rule_failed`); `outpost rules land <id>` tries again.
- `revise` takes the new text as its comment, commits it and asks again.
- `discard` abandons the change.

Only the rule's author answers its decision. A step that fails stores no rule
and leaves the notice `rule not written: <step> failed: <reason>` on the task
or item.

## The daily brief

```sh
outpost brief set --time 08:30 --tz Europe/Berlin
outpost brief            # the last 24 hours, now
outpost brief set --off
```

At its local time, once a day, each member with a brief set gets the
notification `brief`, `Your brief for <date>`. It has three parts:

- **Finished**: per task, the turns that finished; per item, done, landed,
  reverted or abandoned.
- **Needs you**: the open requests and decisions addressed to you.
- **Spent**: the tokens of the turns run on your accounts and of your items'
  sessions.

The brief is off by default, its zone `UTC`.

## Stats

```sh
outpost stats app --days 30
```

For the last 1 to 90 days (default 7), optionally for one workspace: tasks
created and finished, items created, done, abandoned and reverted, landings,
and tokens in and out, in total and per member, most first. Turns on a team
key count in the total only.

## Issue updates

An item imported from a Parley, GitHub or GitLab issue comments on it:

| When | Comment |
|---|---|
| The plan is approved | `Outpost item <n> plans this: change <c>` |
| The item is done | `Done in change <c>, commit <sha7>`, and the issue is closed |
| The landing is reverted | `Reverted: the health check failed on <sha7>` |
| The item is abandoned | `Abandoned by <username>` |

Updates are sent every 30 seconds and retried 2, 5 and 10 minutes after the
first attempt; a last failure leaves the notice `issue <n> not updated:
<reason>` on the item. No item waits for its issue.

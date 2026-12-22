# Work items

A work item is a change the team wants landed in a workspace. Outpost plans it
into a spec package on a branch of its own, implements it, gates and reviews
each version, lands it on the default branch, checks the branch's health and
publishes it to origin. Agents do the work; people decide at the points that
are theirs.

- [Quick start](#quick-start)
- [What a workspace needs](#what-a-workspace-needs)
- [The life of an item](#the-life-of-an-item)
- [Creating an item](#creating-an-item)
- [Planning](#planning)
- [Implementation](#implementation)
- [Gate and review](#gate-and-review)
- [Protected and blocked paths](#protected-and-blocked-paths)
- [Rework](#rework)
- [Landing](#landing)
- [Verifying, repair and revert](#verifying-repair-and-revert)
- [Publishing](#publishing)
- [Holding, taking over and abandoning](#holding-taking-over-and-abandoning)
- [Decisions an item can ask](#decisions-an-item-can-ask)

## Quick start

```sh
outpost items create app --kind feature --title "Export invoices as CSV" --text-file brief.md
outpost items import app 412 --kind defect        # from issue 412 of the hub
outpost items list --mine
outpost items show 3
outpost decide <decision id> approve              # approve the plan
outpost items versions 3
outpost items land 3                              # land now, when it waits
```

Every member reads every item; reading needs the token scope `items:read`,
everything else `items:write`.

## What a workspace needs

A workspace takes items when:

- it allows them (`items_allowed`; see
  [Workspaces](workspaces.md#landing-policy-and-guarantee));
- its default branch holds a spec root (`.specs/`);
- its image holds `speca` 1.6.3 or later, below 2.0, and the `af-spec` and
  `af-impl` skills.

Item sessions run as Claude Code on the owner's own account. The workspace's
`spec` field shows what Outpost last found; registering, rechecking and every
item session check it again.

## The life of an item

```
new -> planning -> ready -> implementing -> reviewing -> landing -> verifying -> publishing -> done
                     ^            ^             |
                     |            +-- rework ---+
                     +------ revert (health failed after landing)
```

An item can also be `abandoned`, and held `paused` or `taken_over`; a held
item starts no session. Every member's event stream carries `item.created`,
`item.state` and `item.reassigned`.

## Creating an item

An item takes a workspace, a kind (`feature`, `defect` or `change`) and
exactly one source:

- a title (1 to 200 characters) and text (1 to 100000 characters):
  `--title` and `--text-file`;
- an issue of the hub, whose title and body become the item's: `--issue <n>`
  or `outpost items import <workspace> <issue>`;
- a package already active on the default branch, which makes the item
  `ready` without planning: `--package <NN>`.

Options: `--no-plan` creates it without starting to plan (start later with
`outpost items plan <n>`); `--no-plan-approval` activates the plan without
asking the owner when the reviewer agrees; `--for <member>` creates it for
someone, offered to them.

A task becomes an item with `outpost tasks promote <n> --kind feature --title
<title>`: the item's text is the task's conversation.

## Planning

The planner runs `/af-spec` on the item's text in a container of the
workspace's image, on the branch `item-<n>`, and writes a spec package. A scope
the planner leaves for later becomes a new item of its own. Outpost pushes the
branch with the hub's credential, which the agent never receives.

A reviewer session then reads the package and answers `agree`, or `object`
with findings. An objection before the third round sends the planner back to
revise. When the reviewer agrees:

- without plan approval, the package is activated at once;
- otherwise the owner gets the decision `plan` (`Plan for item <n>: <title>`),
  whose body names the package, the branch, the draft change on the hub (a
  GitHub pull request, a GitLab merge request or a Parley change, titled
  `Draft: <title>`), the files it touches, the protected paths among them,
  the reviewer's verdict and the findings left. `approve` activates the
  package, `revise` sends the comment to the planner, `abandon` abandons the
  item.

Activation commits `chore: activate package <NN_name>` and the item is
`ready`.

## Implementation

A `ready` item starts once every package its package depends on is finished
on the default branch; it waits with the notice `waiting for package <id>`.
`outpost items implement <n>` starts it at once when nothing else stops it.

The implementer runs `/af-impl` on the branch. Outpost pushes its result and
counts what the hub holds: a new head with every task of the package done is
the next **version**, and the item is `reviewing`. A session that left no new
head, or an unfinished task, fails. At the first version the draft change is
marked ready for review.

`outpost items versions <n>` lists each version with its gate and review:
`pending`, `passed`, `failed`, or `blocked` and `skipped`.

## Gate and review

Each version is checked out and gated with `speca <NN> --gate full`, for at
most 30 minutes. Outpost reports the result as the check `outpost-gate` on
the hub (on Parley on the change's version; on GitHub and GitLab as a commit
status; plain Git takes none).

A reviewer session then reads the package and the diff and answers a verdict
with findings, reported as `outpost-review`. When the gate passed and the
reviewer agrees, the item moves to `landing`. Otherwise it is reworked with
the findings. The third objection in a row asks the owner
`review_disagreement`: side with the reviewer and rework, or side with the
implementer and land.

## Protected and blocked paths

The files a version touches are those that differ from its merge base with
the default branch.

- A version that touches a **blocked** path is neither gated nor reviewed.
  The owner gets the decision `blocked`, listing each file and the glob it
  matches: `revise` reworks with the comment, `abandon` abandons, `take_over`
  hands the branch to the owner.
- A version that touches a path with an **approver** waits at landing for
  every approver of a match (decision `approval`): `approve`, `reject` (which
  reworks the item with the comment) or `abandon`. A new version asks again.

## Rework

A rework runs `/af-impl` again with the findings: the gate's, the reviewer's
and the item's pending notes (`outpost items note <n> <text>`). The new head is
counted as before. A rework that changed nothing has the last version
reviewed again with the implementer's replies, unless the gate still fails.

## Landing

On every tick of the item loop a landing pass runs per workspace, one item at a time:
repair items first, then in the order items reached `landing`. An item lands
when:

- it is not held and the workspace is not paused and is `green` (a repair
  item lands on a red one);
- the hub's policy still requires Outpost's checks;
- no other item holds the workspace's landing and none before it waits;
- no approval, `origin`, `conflict` or `policy` decision of it is open;
- the default branch is in step with origin and its tip has passed the
  health command (a tip not yet checked is checked first).

`outpost items land <n>` tries at once and, when it cannot, says the first
condition that is not met.

Landing reports `outpost-release` passed and lands exactly that version: the
change's land on Parley, the pull request's merge on GitHub, the merge
request's merge on GitLab, or a merge commit pushed by Outpost on plain Git.
The item is `verifying`. Each attempt is listed by `GET
/api/v1/items/{n}/lands`: `landed`, `conflict`, `failed` or `policy_blocked`.

- A conflict reworks the item with the finding `landing conflicts with
  main`; the second in a row asks the owner `conflict`.
- The third failure in a row asks every Admin `origin`.
- A landing the policy blocks holds the workspace and asks every Admin
  `policy`.

## Verifying, repair and revert

The health command runs on the landed commit.

- **Pass**: the item moves to `publishing` and the commit is the workspace's
  healthy head.
- **Fail**: the workspace turns red and Outpost creates one repair item, a
  defect titled `Repair main after item <n>`, planned at once. While the
  workspace is red only the repair item runs and lands.
- **Repair passes**: the workspace turns green and both items go on to
  `publishing`.
- **Repair fails or is abandoned**: the landing is reverted (a revert change
  on Parley, a revert pull or merge request on GitHub and GitLab, a revert
  commit on plain Git) and the item returns to `planning` with a new plan
  decision. When the health command still fails after the revert, every
  Admin is asked `main_red`.

## Publishing

The default branch is pushed to origin where the hub keeps a copy (Parley;
GitHub, GitLab and Git are origin themselves), and the item is `done`. Its
owner gets an `item_done` notification and an entry in the inbox's done
section, with the change, the commit and the tokens the item's sessions used.
A push that fails asks every Admin `origin`.

## Holding, taking over and abandoning

By its owner or an Admin:

- `outpost items pause <n>` and `resume <n>` hold and release it;
- `outpost items takeover <n>` stops its session, holds it `taken_over` and
  prints the `git push <remote> HEAD:<branch>` to send work to its branch;
  `outpost items give-back <n>` counts what the branch then holds and goes on;
- `outpost items abandon <n>` stops its session and cancels its requests and
  decisions. An item whose change is already on the default branch
  (`verifying`, `publishing`) cannot be abandoned.

An Admin reassigns an item with `outpost items reassign <n> <member>`; its
owner offers it with `outpost items offer <n> <member>`.

## Decisions an item can ask

| Decision | Asked | Options |
|---|---|---|
| `plan` | The owner, when a plan is ready | approve, revise, abandon |
| `blocked` | The owner, when a version touches a blocked path | revise, abandon, take_over |
| `review_disagreement` | The owner, after three objections | side_with_reviewer, side_with_implementer, abandon, take_over |
| `approval` | Each approver of a protected path | approve, reject, abandon |
| `conflict` | The owner, after two conflicts in a row | retry, abandon, take_over |
| `session_failed`, `session_limit` | The owner, when a session fails or runs out of turns | retry, abandon, take_over |
| `policy` | Every Admin, when the hub's policy blocks a landing | adopt and recheck on Parley; recheck elsewhere |
| `main_red` | Every Admin, when the default branch stays unhealthy | resume |
| `origin` | Every Admin, when origin cannot be updated | retry |

Answer with `outpost decide <id> <option> [--comment <text>]`; see
[Requests, decisions and notifications](requests-and-notifications.md).

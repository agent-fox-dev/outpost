---
spec_id: "13"
spec_name: "landing_verifying_and_publishing"
title: "Landing, verifying and publishing"
status: "archived"
created_at: "2026-12-19T18:11:41Z"
intent_hash: "bc840de24852bfb109e7c9dbe56d8bce7003e5f3c5b1bad8850ca2f9351ae013"
contract_hash:
  requirements.json: "d1c5865bc958ebd02076ec2d23a98062f8f57aa45f106925e5377df4b1c8c951"
  tasks.json: "46c3a436a9669185332b49128944d152c9386a7f8b69d6fd1c168f4a8b628d2e"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---

# Landing, verifying and publishing

## Intent

An item whose version passed the gate and the review lands on the default
branch through the hub, never over the workspace's policy, and only while
the branch is healthy; the health command then runs on what landed. A
healthy landing is pushed to origin where the hub needs it and the item is
`done`. An unhealthy one turns the workspace red, stops every other
landing, and gets one repair; when the repair does not heal the branch,
Outpost reverts the landing and gives the item back to its owner. A person
is asked only where a rule or a broken branch needs one.

## Goals

- A `landing` item lands exactly its passed version, and only when neither
  it nor its workspace is paused, the workspace is `green`, the policy still
  requires the three checks and the default branch is in sync.
- Every landed commit is checked by the health command before anything else
  lands or is pushed.
- A failed landing is repaired or reverted without a person, who is asked
  only for `approval`, `conflict`, `policy`, `main_red` and `origin`.

## Non-goals

- Issue comments and closing (`15`), delegation (`14`), the web UI
  (`16`), GitLab (`17`).
- Landing an item over the policy, or overriding a hub's checks.

## Background

Package `12` leaves an item `landing` with versions whose `outpost-gate`
and `outpost-review` passed, reported on the hub. Package `04` gives a
workspace its health command and timeout, state `green`/`red`/`held`
through `workspaces.SetState`, protected paths with an approver or
`block`, the policy check (`Hub.Policy`, `AdoptPolicy`) and
`required_checks` on GitHub. Parley lands with `POST .../changes/{n}/land
?wait=60` {expected_version} (200 landed, 202 running, 409
`land_conflict` or `policy_blocked`, 503 `land_failed`), reverts with
`POST .../changes/{n}/revert` (a new change from `revert/<n>`), syncs with
`POST .../sync` (per branch `up_to_date`, `fast_forward`, `ahead`,
`diverged`, ...), and pushes with `POST .../branches/{name}/push`
(`pushed`, `forced`, `up_to_date`).

## Requirements

### When an item may land

A `landing` item lands when neither it nor its workspace is paused, the
workspace is `green`, the policy still requires `outpost-gate`,
`outpost-review` and `outpost-release`, and a sync from origin leaves the
default branch up to date, ahead, or fast-forwarded to a tip the health
command passed on. A policy that no longer requires the checks raises
`policy` (adopt, recheck) and holds the workspace until answered. Items
land one at a time per workspace, repair items first, then in order of
reaching `landing`.

### Landing

Outpost reports `outpost-release` passed on the version and asks the hub to
land exactly that version: Parley with `expected_version`, GitHub by
merging the pull request with its head `sha`, plain Git by Outpost merging
the branch itself. A version touching a protected path with an approver
first asks that approver `approval` (approve, reject, abandon); `reject`
reworks the item with the comment. A conflict reworks the item with a
`conflict` finding; after 2 conflicts in a row Outpost asks `conflict`
(retry, abandon, take_over).

### Verifying

After landing the item is `verifying` and the health command runs on the
landed commit. When it passes, the item is `publishing`. When it fails,
the workspace is `red` with the output, nothing else lands or is pushed,
and one repair `defect` item, owned by the landed item's owner and planned
without a plan decision, runs ahead of all others.

### Repair and revert

When the repair lands and the health command passes, the workspace is
`green` and both items go on. When it does not (its health fails, or it is
abandoned or fails), Outpost reverts the landing, and the item returns to
its owner with its `plan` decision and the health command's output. A
revert that does not heal the branch raises `main_red` (resume), which
rechecks the workspace when answered.

### Publishing

Where the hub needs it (Parley), the default branch is pushed to origin;
the item is `done` and its owner gets an unread notification naming the
change, the commit and the tokens spent. A refused push, a diverged origin
or a sync failing 3 times in a row raises `origin` (retry).

### CLI

`outpost items land` asks for a landing now and answers what blocks it.

End-to-end: an item `landing` on Parley lands its passed version; the
health command passes on the landed commit; the default branch is pushed to
origin; the item is `done`. And: a landing whose health command fails
turns the workspace red; the repair item fails; Outpost reverts the landing
and the item is back with its `plan` decision.

## Design Decisions

1. GitHub lands with `PUT /repos/{o}/{r}/pulls/{n}/merge` {sha,
   merge_method: merge}, whose `sha` makes it land exactly the version;
   plain Git lands by `git merge --no-ff` and `git push` in the item's
   container, since nothing else enforces a policy there.
2. Reverting on GitHub is a revert commit (`git revert -m 1 <merge>`) on a
   branch `revert/<n>`, opened and merged as a pull request; on plain Git
   the same commit pushed to the default branch.
3. Tokens spent are the sum of the input and output tokens of the result
   events of every session of the item.
4. Only one item per workspace lands at a time: the workspace's
   `landing_item` column is taken at a land attempt and kept through
   `verifying` and `publishing`; other items wait in `landing`. A repair
   item lands while the item it repairs holds it.
5. A health check on a fast-forwarded tip is recorded on the workspace
   (`healthy_sha`) so it runs once per tip.
6. The repair item's text is the health command's output with the landed
   item's number and change, and its `plan_approval` is false.
7. A repair item lands while the workspace is red and while the item it
   repairs holds the landing; a revert is Outpost's own change, so Outpost
   reports the three checks passed on it before landing it.
8. Decisions "to every Admin" are one decision per Admin; the others are
   cancelled when one is answered. `policy`, `main_red` and `origin` go to
   the Admins and not, as the source PRD says, to the item's owner: each
   answer acts on the workspace (adopting the policy, rechecking, pushing to
   origin), which only an Admin may do. `conflict` goes to the item's owner.
9. A reverted item returns to `planning`; approving its plan re-applies the
   change on a fresh `item-<n>` and starts a rework with the health output
   as a finding, so the package is not written again.
10. The landing's counters (conflicts, failures, failed syncs) are columns,
   so they survive a restart; every land attempt is a row.
11. "Done" is an inbox section of the owner, as mentions are, because the
   notification settings route lists no notifications.

## Dependencies

- `04`: health command, states, protected paths, policy and hubs.
- `08`: decisions `approval`, `conflict`, `policy`, `main_red`,
  `origin`, `plan`, and notifications.
- `11`: items, sessions and planning.
- `12`: versions, checks and rework.

## Verified External API

- Parley land, revert, sync and branch push: read in Parley's
  `docs/api.md`.
- **unverified**: the `usage` {input_tokens, output_tokens} of Claude Code's
result line; GitHub `PUT /repos/{owner}/{repo}/pulls/{number}/merge`
  {sha, merge_method} (200 merged {sha}; 405 not mergeable; 409 head
  changed) and `POST /repos/{owner}/{repo}/pulls`.

## Glossary

- **landing**: the hub merging an item's version into the default branch.
- **repair item**: a `defect` item made by Outpost to heal a red branch.
- **publishing**: pushing the landed default branch to origin.

---
spec_id: "12"
spec_name: "implementation_gate_and_review"
title: "Implementation, gate and review"
status: "archived"
created_at: "2026-12-19T18:09:41Z"
intent_hash: "4f0b82139f737aa3d49497c36acdea0c8b3e4406b15300ee58404651e6e50966"
contract_hash:
  requirements.json: "0075df68c7849239c9a97a4ec25bf7d8df8211c8ad698d95f27fbc9cafd714b8"
  tasks.json: "6838abbc7e67421e22d44b6f8567825ed3ff5ee2bab89f9170a43fd4c3c30c8d"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---

# Implementation, gate and review

## Intent

A planned item is built, checked and reviewed without a person: an
implementer agent implements the item's active package on its branch,
Outpost runs the package's own gate on every new version and reports it as
a check, a reviewer with a fresh context reviews every gated version and
reports that as a check too, and findings from either go back to the
implementer until both pass. A person is asked only when a version touches
a blocked path or the reviewer keeps objecting. The item then waits to land.

## Goals

- A `ready` item whose package's dependencies are finished on the default
  branch starts implementing with no person involved.
- Outpost counts a version only when the hub shows a new head and spec
  shows no open task of the package.
- Every counted version gets `outpost-gate` and `outpost-review` on the
  hub; both passing moves the item to `landing`.
- A person is asked only for `blocked` and `review_disagreement`.

## Non-goals

- Landing, verifying and publishing (`13`), delegation (`14`), rules and
  issues (`15`), the web UI (`16`) and GitLab (`17`).
- An approval: a review is a check, never an approval of the change.
- Running the gate on the hub: Outpost runs it and reports its verdict.

## Background

Package `11` takes an item to `ready` with an active package on its
branch `item-<n>` (on Parley the fork `<slug>--i<n>`), a draft change
on Parley and GitHub, and one-shot item sessions (`items.Session`).
`af-impl`'s unattended modes are `/af-impl <package> --unattended
--no-merge --result <file>`, ending `complete`, `complete_with_open_items`,
`parked`, `gate_failed`, `push_failed` or a refusal, and `/af-impl
<package> --unattended --rework <findings file> --result <file>`, ending
`reworked`, `nothing_changed`, `rework_failed`, `push_failed` or a
refusal. Its findings file (`af-impl-findings.v1.json`) is an array of
{id, source gate|review|person|health|conflict, text, file?, line?,
criterion?, output?}. `speca <package> --gate full --timeout <d>` runs the
package's linter and tests and answers `result.gate.verdict` `pass`,
`fail` or `not_run`, keeping its state under `$XDG_STATE_HOME`.

## Requirements

### Starting

A `ready` item starts once every package its package's `dependencies`
name is finished on the default branch: `sealed`, or its last task
`done`, as `speca <id>` reports it there. Until then it stays `ready`
with the notice "waiting for package <id>". It starts on its own when its
hold is clear and its workspace not paused, or on `POST
/api/v1/items/<n>/implement` by its owner or an Admin; at most one
implementer session runs per item, and a second start answers `409` "an
implementer session is already running".

### Implementing and counting a version

The implementer is claude-code with the workspace's implementer model in
mode full on `/af-impl <package> --unattended --no-merge --result
<file>`. When it ends, Outpost fetches the branch: a head that differs from
the last counted version, on which `speca <NN>` shows no task `pending` or
`in_progress`, is a new version, recorded with its sha and, on Parley, the
change's version number; a draft change is marked ready. A session that
leaves no new version raises `session_failed` (retry, abandon,
take_over), or `session_limit` when the agent stopped at its turn limit.

### The gate

On every version Outpost reports `outpost-gate` `pending`, runs
`speca <package> --gate full` in a new container on a clean checkout of
that version with an empty state directory, and reports `passed` or
`failed` with a summary. A version touching a protected path that blocks
raises `blocked` (revise, abandon, take_over) and runs no gate.

### The review

The reviewer, a fresh claude-code session with the workspace's reviewer
model, reviews every gated version's diff against the package and answers
`agree` or `object` with findings; Outpost reports `outpost-review`
`passed` or `failed`. Findings of the gate and the review go to the
implementer as `--rework`; a rework that changes nothing is reviewed again
with its replies. When both checks pass the item is `landing`. A third
objection in a row raises `review_disagreement` (side_with_reviewer,
side_with_implementer, abandon, take_over); siding with the implementer
reports `outpost-review` passed, "accepted by <username>".

### CLI

`outpost items implement` and `outpost items versions` call these
endpoints.

End-to-end: a `ready` item with no unfinished dependency starts; the
implementer pushes a version; the gate passes; the reviewer objects once;
the rework pushes a second version; gate and review pass; the item is
`landing` with both checks passed on the hub.

## Design Decisions

1. On Parley checks are reported on the change's version (`PUT
   .../changes/{n}/checks/{name}`); on GitHub as commit statuses on the
   version's sha (`POST /repos/{o}/{r}/statuses/{sha}`), which a personal
   token may write and branch protection can require; on plain Git they
   are recorded in Outpost only.
2. The files a version touches are `git diff --name-only` of the merge base
   with the default branch against the version, computed in the item's
   container, so every hub is treated alike.
3. The gate runs in a new container on the item's volume, in a fresh
   `git worktree` of the version at `/outpost/gate`, with
   `XDG_STATE_HOME` an emptied directory, so no earlier pass is reused and
   no session's leftovers count.
4. The review runs after the gate whatever its verdict, so one rework
   answers both sets of findings.
5. Objections are counted per item across versions and reset by an
   `agree` or a person's answer.
6. GitHub draft pull requests are marked ready through GraphQL's
   `markPullRequestReadyForReview`, since REST cannot.
7. Finding ids are `G<version>-<i>` for the gate, `R<version>-<i>` for the
   review and `P<k>` for a person.
8. A dependency is finished as `speca` counts it: sealed, under
   `archive/`, or with no task pending or in progress.
9. An item is `implementing` while an implementer or rework session
   runs, `reviewing` while its version is gated and reviewed, and `landing`
   once both checks pass.
10. A rework that changes nothing is reviewed again only when the gate
   passed; with the gate failed it raises `session_failed`, so a failing
   gate cannot loop without a person.
11. The gate's state directory is emptied before every run, because
   `speca` reuses a recorded pass otherwise.

## Dependencies

- `04`: protected paths and their `block`, hubs.
- `05`: the engine and the agent driver.
- `08`: decisions `blocked`, `review_disagreement`, `session_failed`,
  `session_limit`.
- `11`: items, item sessions, the package on the item and its draft change.

## Verified External API

- `speca --gate`: read from `speca --help` (v1.6.3-143).
- `af-impl`'s no-merge and rework modes: read from the skill's
  `references/no-merge.md` and `references/rework.md`.
- Parley `PUT /api/v1/workspaces/{slug}/changes/{number}/checks/{name}`
  {status, version, summary} and `PATCH .../changes/{number}` {state:
  "open"}: read in Parley's `docs/api.md`.
- **unverified**: GitHub `POST /repos/{owner}/{repo}/statuses/{sha}`
  {state, context, description} and GraphQL
  `markPullRequestReadyForReview`.

## Glossary

- **version**: a head of the item's branch that Outpost counted.
- **gate**: the package's own linter and tests, run by `speca`.
- **rework**: an implementer session answering findings.

---
spec_id: "17"
spec_name: "gitlab_hub"
title: "GitLab hub"
status: "archived"
created_at: "2026-12-19T18:38:47Z"
intent_hash: "ec72fb6c08cbaf6098b0d5487c91c858db02246567cfca3145b0113224b4ab65"
contract_hash:
  requirements.json: "c8f4f0d2a9423a3d73a664497c3dd50a62849baa46609762c1f4459c73318b5a"
  tasks.json: "95efc53a184de24b859abb9d8015876fff7dd3947e79788570720fc25b236b55"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---

# GitLab hub

## Intent

A team whose repositories live on GitLab uses Outpost as a team on GitHub
does: an Admin registers a GitLab project as a workspace, tasks clone and
push it, items are imported from its issues, open merge requests, report
Outpost's three checks as commit statuses, land by merging and keep the
issue told. GitLab becomes the fourth hub kind, held to the same contract as
the other three, with the same guarantee as GitHub: people with admin rights
can bypass it.

## Goals

- `gitlab` accepted as a hub kind at registration, with the same checks in
  the same order, a hub URL defaulting to `https://gitlab.com/api/v4` and a
  token credential.
- Every method of `internal/hub`'s `Hub` interface implemented for GitLab,
  so every later package works on a GitLab workspace unchanged.
- A stand-in `fakegitlab` for tests, and end-to-end runs of a task and of an
  item on it.

## Non-goals

- GitLab's own CI configuration, pipelines Outpost would start, and external
  status checks (a GitLab Ultimate feature that needs a service of its own).
- Forks on GitLab: changes come from branches of the project, as on GitHub.
- Group-level or instance-level settings.

## Background

`04` defines the `Hub` interface and the registration checks reachable,
default_branch, health and policy; GitHub's hub never fails the policy check
but sets `items_allowed` from its branch protection or `accept_weak_policy`.
Later packages add `CreateFork` (`05`), `ResolveRef` and `CIStatus`
(`07`), `Issue`, `OpenDraftChange` (`11`), `ChangeVersion`,
`MarkReady`, `ReportCheck` (`12`), `Land`, `Revert`, `Sync`,
`PushDefault` (`13`), `AbandonChange`, `CommentIssue` and `CloseIssue`
(`15`); each names its GitHub and plain-Git behaviour, and `09` allows the
hub's hosts through the egress proxy.

## Requirements

### Registering a GitLab workspace

`POST /api/v1/workspaces` with hub `gitlab`, repo the project's path
(`group/sub/project`), a token and an optional hub URL runs the four checks
as on GitHub. GitLab has no way to require named commit statuses on a
protected branch outside GitLab Ultimate, so its policy check never fails
and never allows items by itself: the workspace allows items only when an
Admin registers it with `accept_weak_policy`, recorded in the audit log.
The view shows the guarantee "people with admin rights can bypass it", the
three checks under `required_checks` and, in `policy_advice`, the advice to
turn on "Pipelines must succeed". A project that does not merge with merge
commits allows no items.

### Reading GitLab

Open issues, one issue, a branch, a ref's commit and its commit statuses
are read from GitLab's REST API, following its pages.

### Changes, checks and landing

An item's change is a merge request opened as a draft (title prefixed
`Draft: `), marked ready by removing the prefix, its checks reported as
commit statuses named `outpost-gate`, `outpost-review` and
`outpost-release`, landed by merging the passed version's commit, and
closed when abandoned. A revert is a commit Outpost makes, as on GitHub.

### Issues told

Comments are notes on the issue; closing is a note followed by closing the
issue.

### Errors

A connection failure or the 10-second deadline is `hub.ErrUnreachable`;
an error status is "hub answered <status>: <message>" from GitLab's body
(`message`, or `error_description`, or `error`).

End-to-end: an Admin registers a GitLab project with the weak policy
accepted, a member runs a task that pushes its branch and sees its CI
status; and a member imports issue 7, which is planned, implemented, landed
by merge and closed.

## Design Decisions

1. GitLab counts as a weak policy always: items need `accept_weak_policy`.
   The three checks are reported as commit statuses so people see them, and
   Outpost lands only when all three passed, whatever GitLab enforces.
2. The project is addressed by its URL-encoded path
   (`/projects/group%2Fproject`), so registration needs no numeric id.
3. The token goes in the `PRIVATE-TOKEN` header for API calls and as
   Basic `oauth2:<token>` in `http.extraHeader` for git, the way GitLab
   accepts a personal, project or group access token.
4. A merge request's iid is the change's number everywhere Outpost shows
   one; `NodeID` is empty and `ChangeVersion` answers nil, as on GitHub.
5. Package `04`'s refusal of `gitlab` is lifted, and its messages
   "accept_weak_policy applies to github" and "hub_url applies to parley and
   github" and "hub must be parley, github or git" become "... github and
   gitlab", "... parley, github and gitlab" and "hub must be parley,
   github, gitlab or git"; `04`'s test row for `hub 'gitlab'` moves to this package.
6. Statuses' descriptions are cut to their last 140 characters, as on
   GitHub.
7. Items need a project that merges with merge commits (its `merge_method`
   is `merge`), so the landed sha is a merge commit package 13 can revert
   with `-m 1`.
8. The GitLab hub is built and tested as `hub.NewGitLab` first and wired into
   `hub.Open` and registration last, so no task leaves the `Hub` interface
   half implemented.
9. A GitLab workspace is treated as a GitHub one wherever a later package
   branches by hub (landing, reverts, rules), so this package touches those
   branches.
10. A merge refused only because the pipeline is still running is waited for
   inside `Land` (up to 60 s), not reported as a policy block.
11. A GitLab project's clone URL is derived from the hub URL (the hub URL
   without `/api/v4`, plus `/<repo>.git`), and registration refuses a project
   whose `http_url_to_repo` differs, so every package that opens a hub gets
   the clone URL without a stored column.
12. A merge GitLab refuses for a conflict (422, 406, 409, or 405 with
   `detailed_merge_status` `conflict` or `need_rebase`) is `ErrConflict`;
   other refusals wrap `ErrPolicyBlocked` and keep GitLab's message.
13. The linter compiles the `gitlab_live` test with its build tag, so the
   live test cannot rot unseen.

## Dependencies

- `04` the hub interface and registration; `05` and `07` tasks, refs and
  CI; `09` egress hosts; `11`–`13` items, checks and landing; `15`
  issue comments.

## Verified External API

- **unverified**: GitLab REST API v4 — `GET /projects/:id`,
  `GET /projects/:id/repository/branches/:branch`,
  `GET /projects/:id/repository/commits/:sha`,
  `GET /projects/:id/repository/commits/:sha/statuses`,
  `POST /projects/:id/statuses/:sha`, `GET /projects/:id/issues`,
  `GET /projects/:id/issues/:iid`, `POST /projects/:id/issues/:iid/notes`,
  `PUT /projects/:id/issues/:iid`, `POST /projects/:id/merge_requests`,
  `GET /projects/:id/merge_requests/:iid`,
  `PUT /projects/:id/merge_requests/:iid`,
  `PUT /projects/:id/merge_requests/:iid/merge`, pagination by
  `X-Next-Page`, `detailed_merge_status`. Written from GitLab's documentation
  as known, not read in this run; `internal/hub/gitlab_live_test.go` holds
  the stand-in to a real project when credentials are given.

## Glossary

- **Merge request (MR)**: GitLab's change; its `iid` is its number in the
  project.

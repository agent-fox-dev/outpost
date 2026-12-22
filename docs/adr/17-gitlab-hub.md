# The GitLab hub: decisions the code follows

Package `17_gitlab_hub`. Each entry is a rule the code follows where the
specification said something else or nothing, with where it lives.

## The client

- Every call addresses the project as its path escaped as one segment
  (`grp%2Fapp`), and branch and ref segments likewise. A list follows
  `X-Next-Page` until it is empty, 100 a page. (`internal/hub/gitlab.go`:
  `project`, `pages`)
- An error answer's message is GitLab's `message` (a string, a list joined
  by `; `, or an object flattened to `key: v1, v2` sorted by key and joined
  by `; `), else an OAuth `error_description` or `error`, else the body.
  It passes through the hubs' shared `oneLine`, which cuts at 200 bytes
  with `…`, rather than the spec's "first 200 bytes trimmed": every hub
  answers the same shape. (`gitLabMessage`, `flatten`)
- `Policy` answers a 5xx as unreachable, so a registration or a recheck
  answers 503 and stores nothing rather than reading a weak policy. A project whose `merge_method` is
  not `merge` answers `hub.Policy.ItemsReason` `GitLab project must use
  merge commits`, a field added to `hub.Policy` for it; the workspaces and
  the landing read it before the weak policy. (`internal/hub/hub.go`)
- GitLab answers `ChangeLanded`, which the spec does not name: it reads the
  merge request and answers `merge_commit_sha` once merged, so a land
  whose answer was lost is found as on GitHub.
- `Land` polls a pipeline still running every 5 s for 60 s
  (`GitLabLandPoll`, `GitLabLandWait`, set by `SetLandWait` in tests). A
  200 without `merge_commit_sha` is an error, as the spec says. The
  project merged all the same (its merge method changed after the policy
  was read), so `ChangeLanded` answers a merged request's merge commit,
  else its squash commit, else its head, and the landing's read after a
  failed land finds it.

## Registration

- A clone URL that differs from the one derived from `hub_url` is a plain
  400 with the spec's text, not `check reachable failed: ...`, because the
  fix is a field of the request; `Reachable` returns a
  `*hub.CloneURLError` and the registration maps it. On a recheck the same
  error is the reachable check's reason. (`internal/workspaces/register.go`:
  `answerCheck`)
- `workspaces.CheckError` keeps its cause and unwraps to it, so a caller
  can tell a `CloneURLError` from another failure.
  (`internal/workspaces/checks.go`)
- `ReasonProjectUnreadable` names a project the policy check could not
  read. (`checks.go`)
- `policy_advice` is a field of every workspace, empty except on GitLab,
  where Outpost cannot read or set "Pipelines must succeed".
  (`internal/workspaces/workspaces.go`: `policyAdvice`)
- `server.Options.OpenHub` opens the hubs of the workspace handlers, nil
  meaning `hub.Open`; `servertest.WithOpenHub` sets it. The spec asked for
  the option without naming the server package.
  (`internal/server/server.go`, `internal/servertest/servertest.go`)
- The workspaces table's `CHECK (hub IN (...))` gains `gitlab`. A database
  made before it is rebuilt at start from its own statement with the check
  widened, its added columns and rows kept, foreign keys off on the
  rebuilding connection and checked with `foreign_key_check` before the
  commit. (`internal/store/schema.go`: `allowGitLabHub`)

## Items, rules and issues

- The landing reads the policy before each attempt; an `ItemsReason`
  holds the workspace with that reason and offers `recheck`, as a GitHub
  protection that lost its checks does. (`internal/items/land.go`:
  `policyHolds`, `holdForPolicy`)
- Rules and reverts take GitLab down GitHub's path, which every hub that is
  neither Parley nor Git already takes: no change to `internal/rules` or
  `internal/items/repair.go` was needed.
- An issue close on GitLab is the note, then `state_event: close`, like
  GitHub's comment then `state: closed`. (`internal/rules/issues.go`)

## Sessions

- A GitLab workspace's hub URL host is allowed through the egress proxy,
  on any port, as every hub's is; its clone URL has the same host. Its
  repo is a project path, so its group is not taken for a host, as a
  clone URL's host is on Git. A session gets no
  workspace token of its own: the agent pushes with whatever git credential
  its member's secrets give it. (`internal/guard/guard.go`)

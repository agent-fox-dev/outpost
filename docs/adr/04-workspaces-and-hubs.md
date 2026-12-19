# Workspaces and hubs: decisions the code follows

Package `04_workspaces_and_hubs`. Each entry is a rule the code follows where
the specification said something else or nothing, with where it lives.

## Storage

- A row the bootstrap admin token wrote stores `created_by` NULL, as every
  Outpost table does (the column references `users`); the audit actor is
  `admin_token`. (`internal/workspaces/register.go`, `protect.go`)
- Workspace credentials are sealed with the server's vault, so a start whose
  secret key is missing while a workspace credential is stored is refused like
  one with stored secrets. (`internal/server/server.go`, `loadVault`)
- `hub_rules` is a column of `outpost_workspaces` from its first version;
  `outpost_secrets.workspaces` is added to existing databases by
  `store.AddColumn`. (`internal/store`)

## Registration

- Inputs the contract gives no message for are refused with 400 naming the
  field before any hub or engine call (a `hub_url` that is not http(s), a
  credential that is not a string, an empty `credential_user`, a malformed
  `protected` list or `models`, a flag that is not a boolean, a GitHub repo
  that is not `owner/name`).
- `adopt_policy` and `accept_weak_policy` are refused on another hub only when
  true; `credential_user` and `hub_url` whenever present and not null.
- A glob given twice in `protected` answers 409 `protected[<i>]: glob <glob>
  is already protected`.
- Protected rules are written to the Parley hub after the checks pass and
  before the insert's transaction, so SQLite's write lock is not held across
  hub calls; a refused write removes the rules already written and stores
  nothing, as does a failed transaction.
- GitHub's policy check never fails: an error status reading the required
  status checks, other than 404, is logged and read as protection that does
  not require Outpost's checks.
- `hub.Spec` carries `DefaultBranch`, the branch whose protection GitHub's
  `Policy` reads.

## The view and the recheck

- On GitHub `required_checks` is the three checks while the branch protection
  lacks them and `[]` once it requires them, at registration and recheck
  alike. An accepted weak policy stays `weak_policy: true`; its `items_reason`
  `an Admin accepted the weak policy` shows only while the protection lacks
  the checks.
- A recheck recomputes `items_allowed` and `items_reason` only when every
  check passes; a red or held recheck keeps them.
- A hub that answers an error status where Outpost writes its policy or lists
  its issues answers 502 `hub answered <status>: <message>`. Protect and
  unprotect read the Parley policy before writing it.
- `DELETE .../protected` without a glob answers 400 `glob is required`.

## Settings and secrets

- A PATCH field given as null (or `models` as a whole) is kept; only a role
  inside `models` set to null is removed. The body is checked (400) before the
  workspace is looked up (404).
- A team secret's `workspaces` that is not a list of strings answers 400
  `workspaces must be a list of workspace ids or names`.
- The session preview resolves the workspace (404) before the account (409).

## The CLI

- `outpost team secrets set --workspace` is built in the shared `secretsCmd`
  (`internal/cli/secrets.go`), for the team variant only.
- `unprotect` encodes the glob with `url.Values` (`glob=db%2F%2A%2A`).
- `recheck` waits 600 + 120 s, or `--health-timeout S` + 120 s.
- An empty `--credential-file` exits 2 `<file>: empty file`.

## Tests

- The fake libpod API of the serve and Podman tests listens on a unix socket
  and falls back to loopback TCP when the bind is refused (in a sandbox).
- The Podman path's smoke test is behind the build tag `podman`; `speca`
  runs it only with `GOFLAGS=-tags=podman` and a reachable Podman socket.

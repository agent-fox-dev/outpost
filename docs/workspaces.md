# Workspaces

A workspace is a repository the team keeps on a hub, registered with Outpost.
It names the hub, the default branch, the container image every session runs
in and a health command that says whether the default branch is healthy.
Tasks and work items always belong to a workspace. Members read workspaces;
Admins register and change them.

- [Quick start](#quick-start)
- [Hubs](#hubs)
- [Registering](#registering)
- [Landing policy and guarantee](#landing-policy-and-guarantee)
- [Protected paths](#protected-paths)
- [State and recheck](#state-and-recheck)
- [Settings](#settings)
- [Capabilities and issues](#capabilities-and-issues)
- [When the hub or engine is away](#when-the-hub-or-engine-is-away)
- [The workspace object](#the-workspace-object)

## Quick start

```sh
# Register (Admin). The hub's token is read from stdin.
outpost workspaces register app --hub github --repo acme/app \
  --default-branch main --health 'make test' --image ghcr.io/acme/app-dev:latest \
  --protect 'migrations/**=<member id>' < github-token.txt

outpost workspaces list
outpost workspaces show app
outpost workspaces set app --model reviewer=claude-sonnet-4-5 --allowed-hosts pypi.org,files.pythonhosted.org
outpost workspaces recheck app
```

Every workspace route and command takes the workspace's id or its name.

## Hubs

| Hub | `repo` | Credential | `hub_url` |
|---|---|---|---|
| `github` | `owner/name` | A token, required | The API base URL, default `https://api.github.com` |
| `gitlab` | The project path, `group/project` or deeper | A personal, project or group access token, required | The instance's `/api/v4`, default `https://gitlab.com/api/v4` |
| `parley` | The Parley workspace's slug | A token, required | Required |
| `git` | A clone URL | Optional, sent as HTTP Basic with the API field `credential_user` (default `git`) | Not taken |

Neither `hub_url` nor a `repo` URL may hold a credential (400 `<field> must not
hold a credential; send it as credential`). The credential is stored encrypted
and never returned.

## Registering

`outpost workspaces register` (`POST /api/v1/workspaces`) checks every field
first, then runs four checks in order. The first that fails answers 400
`check <name> failed: <reason>` and nothing is stored.

1. **reachable**: the credential reads the repository.
2. **default_branch**: the branch exists and follows origin.
3. **health**: one container clones the branch's head into a volume with the
   credential; a second runs `sh -c <health command>` in `/workspace` on that
   volume, without the credential. Exit 0 passes. A failure reports the exit
   code and the last 20 lines of output, or `timed out after <n> s`. Both
   containers and the volume are removed.
4. **policy**: see the next section.

Rules for the fields:

- `name` matches `^[a-z0-9][a-z0-9-]{0,62}$` and is unique.
- `image` must hold `git` and `sh`; see
  [Installation](installation.md#requirements) for what sessions need in it.
- `health_timeout_s` is 1 to 3600, default 600. Registering takes as long as
  the health command. The CLI waits up to the timeout plus 120 seconds.

## Landing policy and guarantee

Outpost reports three checks on every change it lands: `outpost-gate`,
`outpost-review` and `outpost-release`. Whether the hub enforces them decides
whether the workspace takes work items.

- **Parley**: the policy check passes when the policy requires all three.
  With `--adopt-policy` Outpost adds them first. Without it, a policy that
  lacks them fails registration.
- **GitHub**: the default branch's required status checks are read. When
  they lack the three, the workspace is stored for tasks only
  (`items_allowed` false), unless the Admin registers with
  `--accept-weak-policy`, which is audited and shown as `weak_policy`.
- **GitLab**: Outpost cannot read whether a pipeline must pass, so the policy
  is always weak: tasks only, unless the Admin accepts the weak policy. A
  project whose merge method is not merge commits takes no items even then.
  `policy_advice` reads `turn on 'Pipelines must succeed' in the project's
  merge request settings`.
- **Plain Git**: the policy is Outpost's own.

The workspace's `guarantee` says who can land without Outpost's checks:

| Hub | `guarantee` |
|---|---|
| Parley | `nobody can bypass the policy` |
| GitHub, GitLab | `people with admin rights can bypass it` |
| Git | `anyone with push rights can bypass it` |

## Protected paths

A protected path makes landing a change that touches it wait for a person, or
refuses it outright.

```sh
outpost workspaces protect app 'billing/**' --approver <member id>
outpost workspaces protect app 'secrets/**' --block
outpost workspaces unprotect app 'billing/**'
```

`**` matches across directories. A path with an approver makes every version
that touches it wait for that member's approval before it lands; a blocked
path stops the version before its gate, and its owner decides (see
[Work items](work-items.md#protected-and-blocked-paths)). On Parley the rule is
also written into the hub's policy as `outpost-<id>`, and the policy's own
rules show in `protected_paths`, read-only, with `origin: "hub"`.

While no path is protected, the workspace carries the warning `every change
lands without a person: no path is protected`.

## State and recheck

A workspace is `green`, `red` or `held`.

- `red`: a check failed on recheck, or the health command failed on a landed
  commit. While a workspace is red, only its repair item runs sessions and
  lands.
- `held`: a Parley policy no longer requires Outpost's checks, or a landing
  was blocked by the policy. GitHub and GitLab workspaces are never held by a
  recheck.

`outpost workspaces recheck <workspace>` runs the four checks again, without
adopting a policy, and sets the state. On GitHub and GitLab it recomputes
`items_allowed`. A recheck whose settings changed while it ran answers 409
and stores nothing.

## Settings

`outpost workspaces set` (`PATCH /api/v1/workspaces/{ref}`) changes:

- `--model ROLE=MODEL[@PROVIDER]`, for the roles `planner`, `implementer` and
  `reviewer`. The reviewer reviews risky actions and plans; it must be a
  Claude model. Roles are merged one by one.
- `--health` and `--health-timeout`, the health command and its timeout.
- `--image`, the sessions' image.
- `--allowed-hosts`, up to 100 host names or `*.domain` entries a task in
  `auto` mode may reach without a review; see
  [Sandbox and credentials](sandbox-and-credentials.md#hosts-a-task-may-reach).
- `--paused` and `--resumed`. A paused workspace starts no item work and lands
  nothing.

A field that breaks its rule answers 400 and changes nothing.

## Capabilities and issues

`capabilities` maps `issues`, `ci` and `forks` to `{available, reason}`:

| Hub | issues | ci | forks |
|---|---|---|---|
| Parley | yes | yes | yes |
| GitHub, GitLab | yes | yes | no: task branches are used |
| Git | no | no | no |

`outpost workspaces issues <workspace>` lists the hub's open issues, pull
requests left out. A work item can be created from one; see
[Work items](work-items.md#creating-an-item).

## When the hub or engine is away

- A hub that does not answer within 10 seconds (a Parley sync: 150 seconds)
  makes only the calls that need it answer 503 `hub <url> unreachable:
  <reason>`.
- A hub that answers an error when Outpost writes its policy or lists its
  issues answers 502 `hub answered <status>: <message>`.
- A container engine that does not answer makes registering and rechecking
  answer 503 `container engine unreachable: <reason>`.

None of them stores anything or changes a state.

## The workspace object

`{id, name, hub, repo, hub_url, default_branch, health_command,
health_timeout_s, image, state, state_reason, guarantee, items_allowed,
items_reason, weak_policy, required_checks, policy_advice, capabilities,
protected_paths, models, allowed_hosts, paused, spec, warnings}`. `spec` is what
Outpost last found of the default branch's spec root and the image's `speca`;
see [Work items](work-items.md). The [API reference](api.md) has the types.

# Team and access

One Outpost server serves one team. People sign in through an OAuth provider,
join by invite, and hold the role `member` or `admin`. Each member connects
the agent accounts their sessions run on and keeps personal secrets; Admins
keep team keys and team secrets. Every change to access and secrets is
recorded in an audit log.

- [Quick start](#quick-start)
- [Signing in](#signing-in)
- [Members and roles](#members-and-roles)
- [Invites](#invites)
- [Tokens and scopes](#tokens-and-scopes)
- [Agent accounts](#agent-accounts)
- [Team keys](#team-keys)
- [Secrets](#secrets)
- [What a session receives](#what-a-session-receives)
- [The audit log](#the-audit-log)

## Quick start

```sh
outpost login --endpoint-url https://outpost.example.com   # browser sign-in
outpost team invites create --role member                  # Admin: prints the link once
outpost invites accept <token>                             # the invitee joins
outpost accounts add --agent claude-code --kind subscription --name personal < credentials.json
outpost secrets set NPM_TOKEN < npm-token.txt
outpost session-preview --agent claude-code --workspace app
```

A credential or a secret value is never an argument: the commands read it from
standard input or `--from-file`.

## Signing in

Signing in trades the provider's code for an API key: `POST
/api/v1/auth/callback` with `{provider, code, redirect_uri}` returns the user
and a new key. `outpost login` and the web UI both do this. The first person
who signs in with the bootstrap admin email, in any letter case, joins the team
as an Admin. Everyone else joins by invite.

A signed-in user who has not joined gets 403 `not a member of the team` from
the team's routes.

## Members and roles

`GET /api/v1/team` (`outpost team show`) lists the team's name and its
members, in the order they joined, each `admin` or `member`.

- Admins invite people, change roles, remove members, register and change
  workspaces, keep team keys and team secrets, read the audit log, and
  reassign the work of members who left.
- Members do everything else: run tasks and items, share them, answer what
  is addressed to them.

An Admin changes a role with `outpost team members set-role <id>
admin|member` and removes a member with `outpost team members remove <id>`,
which also revokes every API key and token that member held. The team's last
Admin can be neither demoted nor removed (409 `cannot remove the last admin`).

## Invites

An Admin creates an invite with a role (`member` or `admin`) and a lifetime of
1 to 30 days (default 7):

```sh
outpost team invites create --role admin --expires-days 3
```

Its 64-hex token and its link, `<external_url>/join/<token>`, are shown once;
the server keeps only the token's SHA-256. A signed-in non-member joins with
`outpost invites accept <token>` or by opening the link. An invite works once;
a revoked, used or expired one answers 410. The bootstrap admin token cannot
join. The request log names the accept route, never the token.

`outpost team invites list` and `outpost team invites revoke <id>` manage open
invites.

## Tokens and scopes

Every request carries a credential as `Authorization: Bearer <key>`:

- **API keys** come from signing in. `outpost keys` manages them.
- **Personal access tokens** are made with `outpost tokens` and can be limited
  to scopes. Besides apikit's own, Outpost's scopes are:

  | Scope | Allows |
  |---|---|
  | `tasks:read` | Reading tasks, transcripts, the inbox, task events and notifications |
  | `tasks:drive` | Creating and driving tasks |
  | `items:read` | Reading work items |
  | `items:write` | Creating and moving work items |
  | `decisions:answer` | Answering decisions |
  | `workspaces:admin` | Registering and changing workspaces (with the Admin role) |
  | `team:read` | Reading the team, team keys and workspaces |
  | `team:admin` | Invites, members, team keys, team secrets and the audit log (with the Admin role) |
  | `me:manage` | The personal routes under `/api/v1/me` |

- **Session tokens** are personal access tokens Outpost gives a task's agent;
  see [Events and MCP](events-and-mcp.md#session-tokens).
- **The bootstrap admin token** alone may call apikit's admin routes
  (`/users…`, and `/orgs…` except reading an organization and its members);
  any other credential gets 403 `only the admin token may call this endpoint`.
  It has no personal accounts or secrets: everything under `/api/v1/me`
  answers it 403.

## Agent accounts

An agent account is the credential an agent's session runs on. A member
connects their own:

```sh
outpost accounts add --agent claude-code --kind api_key --name work < key.txt
outpost accounts list
outpost accounts remove <id>
```

- `agent` is `claude-code` or `codex`.
- `kind` is `subscription` (the credential a personal subscription's sign-in
  leaves; for Codex the `auth.json` of a ChatGPT login) or `api_key`.
- `name` is 1 to 64 characters, the credential 1 to 16384 bytes.

The credential is stored encrypted and never returned. A member sees only
their own accounts. Another member's account is never used for their turns;
a member who drives someone else's task runs on their own account (see
[Tasks](tasks.md#driving)).

## Team keys

An Admin adds an API key every member can run on:

```sh
outpost team keys add --agent codex --name shared < key.txt
outpost team keys list
outpost team keys remove <id>
```

A team key is always an API key; a subscription belongs to its owner (400
`team keys are API keys; a subscription belongs to its owner`). Every member
lists the team keys. A session uses a team key only when its member has no
account of their own for the agent, and each use is audited as
`team_account.use`.

## Secrets

A secret is a named value a session's scripts and agent receive as an
environment variable.

```sh
outpost secrets set NPM_TOKEN < token.txt                         # personal
outpost team secrets set SENTRY_DSN --workspace app < dsn.txt     # team, Admin only
outpost secrets list
outpost secrets delete NPM_TOKEN
```

- A name matches `^[A-Z_][A-Z0-9_]{0,63}$`; a value is 1 to 65536 bytes.
- Setting a secret replaces its value. Lists show names and update times,
  never values.
- A personal secret applies to every session of its member.
- A team secret applies to every session of the team, or, with `--workspace`
  (repeatable), only to sessions in those workspaces. Setting it again without
  workspaces keeps the stored list; an empty list makes it every workspace's
  again. Team secrets are the Admins' alone, their list included.
- A personal secret wins over a team secret of the same name.

## What a session receives

`outpost session-preview --agent <agent> [--workspace <workspace>]` (`GET
/api/v1/me/session-preview`) shows what a session of yours would run on and
receive, without starting anything:

- **The account:** your own for that agent (a subscription before an API key,
  the newest first), else the team's oldest key for it. With neither, the
  answer is 409 `connect an account for <agent>`.
- **The secrets:** the team secrets for that workspace (those with no
  workspace list and those whose list names it) and your personal ones.

Secret names a session cannot take (`HOME`, `PATH`, `OUTPOST_*`, or an
agent's credential variable) are left out with a notice. Provider tokens
reach the session as placeholders; see
[Sandbox and credentials](sandbox-and-credentials.md#credentials).

## The audit log

Each change to the team's access, secrets and ownership of work records one
entry in the same transaction, so a refused change records nothing. An entry
is `{id, at, actor, action, subject, details}` and never holds a secret value.

| Action | Recorded when |
|---|---|
| `invite.create`, `invite.revoke`, `invite.accept` | An invite is made, revoked or used |
| `member.role` (`{from, to}`), `member.remove` | A role changes, a member is removed |
| `team_key.add`, `team_key.remove` | A team key is added or removed |
| `secret.set`, `secret.delete` | A secret is set or deleted |
| `secret.use`, `team_account.use` | A session receives a secret or runs on a team key |
| `workspace.accept_weak_policy` | An Admin registers a workspace whose hub does not enforce Outpost's checks |
| `task.access`, `task.grant`, `task.ungrant` | A task's sharing changes |
| `offer.create`, `offer.accept`, `offer.decline`, `offer.withdraw` | Work is offered, accepted, declined or withdrawn |
| `task.reassign`, `item.reassign` | An Admin reassigns work |
| `task.takeover`, `item.takeover`, `task.resume`, `item.give_back` | Work is taken over or handed back |
| `task.spawn` | A task spawns a child |
| `request.answer`, `decision.answer` | A request or decision is answered |

Admins read it newest first:

```sh
outpost audit --action member.role --since 2026-01-01T00:00:00Z --limit 50
```

Filters are `action`, `actor` (a user id), `since` and `until` (RFC 3339,
inclusive), `before` (an entry id) and `limit` (1 to 500, default 100). The
answer's `next_before` is the `before` of the next page, or null. Entries older
than 365 days are removed.

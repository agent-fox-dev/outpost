# The outpost command line

`outpost` is one binary with two jobs. `outpost serve` runs the Outpost server; every other command is a client of that server's HTTP API, used by team members to register workspaces, run and drive agent tasks, plan and land work items, answer requests and decisions, and manage the team. Two commands, `guard` and `guard pre-push`, run inside task containers as hooks and are not meant to be typed by hand.

## Index

- [Getting started](#getting-started): [server and credentials](#server-and-credentials), [global flags](#global-flags), [output](#output), [exit codes](#exit-codes)
- [accounts](#accounts): [add](#accounts-add), [list](#accounts-list), [remove](#accounts-remove)
- [answer](#answer)
- [audit](#audit)
- [brief](#brief): [set](#brief-set)
- [decide](#decide)
- [decisions](#decisions): [show](#decisions-show)
- [events](#events)
- [guard](#guard): [pre-push](#guard-pre-push)
- [inbox](#inbox)
- [invites](#invites): [accept](#invites-accept)
- [items](#items): [abandon](#items-abandon), [create](#items-create), [give-back](#items-give-back), [implement](#items-implement), [import](#items-import), [land](#items-land), [list](#items-list), [note](#items-note), [offer](#items-offer), [pause](#items-pause), [plan](#items-plan), [reassign](#items-reassign), [resume](#items-resume), [show](#items-show), [takeover](#items-takeover), [thread](#items-thread), [versions](#items-versions)
- [keys](#keys): [list](#keys-list), [refresh](#keys-refresh), [revoke](#keys-revoke)
- [login](#login)
- [notifications](#notifications): [set](#notifications-set), [show](#notifications-show)
- [offers](#offers): [withdraw](#offers-withdraw)
- [rules](#rules): [land](#rules-land)
- [secrets](#secrets): [delete](#secrets-delete), [list](#secrets-list), [set](#secrets-set)
- [serve](#serve)
- [session-preview](#session-preview)
- [stats](#stats)
- [tasks](#tasks): [archive](#tasks-archive), [checkin](#tasks-checkin), [checkins](#tasks-checkins), [comment](#tasks-comment), [create](#tasks-create), [diff](#tasks-diff), [grant](#tasks-grant), [list](#tasks-list), [note](#tasks-note), [offer](#tasks-offer), [preview](#tasks-preview), [promote](#tasks-promote), [reassign](#tasks-reassign), [resume](#tasks-resume), [retry](#tasks-retry), [send](#tasks-send), [services](#tasks-services), [set](#tasks-set), [setup](#tasks-setup), [share](#tasks-share), [show](#tasks-show), [stop](#tasks-stop), [takeover](#tasks-takeover), [terminal](#tasks-terminal), [thread](#tasks-thread), [transcript](#tasks-transcript), [uncheckin](#tasks-uncheckin), [ungrant](#tasks-ungrant), [wait-ci](#tasks-wait-ci), [withdraw](#tasks-withdraw)
- [team](#team): [show](#team-show), [invites](#team-invites) ([create](#team-invites-create), [list](#team-invites-list), [revoke](#team-invites-revoke)), [keys](#team-keys) ([add](#team-keys-add), [list](#team-keys-list), [remove](#team-keys-remove)), [members](#team-members) ([remove](#team-members-remove), [set-role](#team-members-set-role)), [secrets](#team-secrets) ([delete](#team-secrets-delete), [list](#team-secrets-list), [set](#team-secrets-set))
- [tokens](#tokens): [add](#tokens-add), [create](#tokens-create), [list](#tokens-list), [remove](#tokens-remove), [replace](#tokens-replace), [revoke](#tokens-revoke), [show](#tokens-show)
- [user](#user): [show](#user-show), [update](#user-update)
- [version](#version)
- [workspaces](#workspaces): [issues](#workspaces-issues), [list](#workspaces-list), [protect](#workspaces-protect), [recheck](#workspaces-recheck), [register](#workspaces-register), [set](#workspaces-set), [show](#workspaces-show), [unprotect](#workspaces-unprotect)

`outpost help <command>` and `outpost <command> --help` print the same usage, flags and arguments as this page. `outpost help --json` prints the whole command tree as JSON: each command's name, description, arguments, flags and, for the library commands, the API method and path.

## Getting started

### Server and credentials

Every client command needs two settings, the server's URL and an API key, and reads each from the first of these that is set and not empty:

1. the flag (`--endpoint-url`, `--api-key`);
2. the environment variable `AK_ENDPOINT_URL` or `AK_API_KEY`, else the bare `ENDPOINT_URL` or `API_KEY`;
3. `endpoint_url` or `api_key` in `config.toml`.

`--user-id` (`AK_USER_ID`, `USER_ID`, `user_id`) is optional and resolved the same way. The CA file is `--ca-file`, else `AK_CA_FILE`, else `ca_file`; it has no bare variable.

`config.toml` lives in `$AK_CONFIG_DIR`, else `~/.ak`. The first client command creates the directory (mode 0700) and a file with four empty keys (mode 0600):

```toml
endpoint_url = ""
user_id = ""
api_key = ""
ca_file = ""
```

`$VAR` references in the file are expanded from the environment when it is read.

The usual way to fill the file is [`outpost login`](#login), which signs in through the browser and stores the endpoint, the user id, a new API key and the CA file:

```sh
outpost login --endpoint-url https://outpost.example.com
outpost team show
```

A script can pass a key it already has instead, on standard input:

```sh
echo "$OUTPOST_KEY" | outpost login --endpoint-url https://outpost.example.com --api-key -
```

Without an endpoint or a key a command stops before any request, exit code 2:

```json
{
  "error": {
    "code": 0,
    "message": "endpoint_url is not set: provide via --endpoint-url, $AK_ENDPOINT_URL, or config file"
  }
}
```

`--ca-file` names a PEM file of CA certificates the CLI trusts in addition to the system's, for a server whose certificate a private CA signed. It applies to `https://` endpoints. A file that cannot be read or holds no certificate fails the command before it connects, and a certificate that fails verification gives `server certificate is not trusted: <endpoint_url>: <reason>` without sending the key. `outpost events` reads only `--ca-file` and `AK_CA_FILE`, not `ca_file` of `config.toml`.

`serve`, `guard`, `guard pre-push`, `version`, `login` and `help` need no key. `version` and `login` read the endpoint as above; `guard` reads its own settings, described [there](#guard).

Each request waits at most 30 seconds, except `workspaces register` and `workspaces recheck` (the health timeout plus 120 seconds), `events` and `tasks terminal` (no limit).

### Global flags

Every command takes these, from `outpost --help`:

| Flag | Type | Meaning |
|---|---|---|
| `--endpoint-url` | string | The server's URL, such as `https://outpost.example.com`. |
| `--api-key` | string | The API key sent as the bearer token. |
| `--user-id` | string | The authenticated user's UUID; `login` stores it. |
| `--ca-file` | string | A PEM file of CA certificates to trust in addition to the system's. |
| `--json` | bool | Print the API's answer as JSON instead of the plain summary. |
| `-h`, `--help` | bool | Print the command's help. |

### Output

Outpost's own commands print a plain-text summary, one line per thing in most cases; each section below gives the lines. With `--json` they print the API's answer body as indented JSON instead, and nothing for an answer without a body. A command that sends only the flags given leaves the rest to the server's defaults.

The library commands (`login`, `user`, `keys`, `tokens`, `version`) always print JSON on standard output and put their status messages, such as `Logged in as <username>`, on standard error. `events` always prints one JSON object per line.

Errors are printed on standard output as a JSON envelope. `code` is the API's error code for an API error, 2 for a request that got no answer, and 0 for a command the CLI refused before sending anything:

```json
{
  "error": {
    "code": 404,
    "message": "task not found"
  }
}
```

A credential or secret value is never an argument. `accounts add`, `team keys add`, `secrets set`, `team secrets set` and `workspaces register` read it from standard input or a file named by a flag, with one trailing line break removed. `tasks create` reads its prompt the same way when `--prompt` is absent.

Workspaces are named by their id or their name, tasks and items by their number, members by their username or id where the help says so.

### Exit codes

| Code | When |
|---|---|
| 0 | The command succeeded. `events` also exits 0 when interrupted, and `tasks terminal` when the shell exits. |
| 1 | The API answered an error; the envelope holds its code and message. `guard pre-push` exits 1 when Outpost refuses the push. `serve` exits 1 on any failure before it listens. |
| 2 | The CLI refused the command before sending a request, or the request got no answer: a wrong number of arguments, an unknown flag, a required flag missing, two flags that exclude each other, an empty value on standard input, a missing endpoint or key, an unreachable server, an untrusted certificate. Every failure of `login` exits 2, a key the server refuses included. |

`guard pre-push` exits with the code of the repository's previous pre-push hook when Outpost allows the push and such a hook runs.

## accounts

Connects, lists and removes your own agent accounts: the subscriptions and API keys your sessions run on.

```
outpost accounts [command]
```

### accounts add

Connects an agent account. The credential is read from standard input, or from `--from-file`.

```
outpost accounts add [flags]
```

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--agent` | string | | The agent the account is for: `claude-code` or `codex`. |
| `--kind` | string | | `subscription` or `api_key`. |
| `--name` | string | | A name for the account, 1 to 64 characters. |
| `--from-file` | string | | Read the credential from this file instead of standard input. |

```sh
outpost accounts add --agent claude-code --kind api_key --name work < key.txt
```

Prints `Connected account <id>  <agent>  <kind>  <name>`; never the credential. An empty credential exits 2 with `no value on stdin` or `<file>: empty file`. Calls `POST /api/v1/me/accounts`.

### accounts list

Lists your agent accounts.

```
outpost accounts list [flags]
```

```sh
outpost accounts list
```

Prints `<id>  <agent>  <kind>  <name>  connected <created_at>` per account, or `No accounts`. Calls `GET /api/v1/me/accounts`.

### accounts remove

Removes one of your agent accounts.

```
outpost accounts remove <id> [flags]
```

Arguments: `<id>`, the account's id.

```sh
outpost accounts remove 3f1c9a2e-0b7d-4e55-9a51-1f2d3c4b5a69
```

Prints `Removed account <id>`. Calls `DELETE /api/v1/me/accounts/<id>`.

## answer

Answers a request a task asked you. With `--record` the answer is also recorded as a rule, which [`rules land`](#rules-land) later lands in the repository.

```
outpost answer <id> <answer> [flags]
```

Arguments: `<id>`, the request's id from [`inbox`](#inbox); `<answer>`, the text of the answer.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--record` | string | | Also record the answer as a rule: `adr`, `steering` or `decision`. |

```sh
outpost answer 7d0e5c1a "Use the staging database" --record steering
```

Prints `answered <id>`, then `rule <id>: <path>` when a rule was recorded. Calls `POST /api/v1/requests/<id>/answer`.

## audit

Reads the team's audit log, newest first, one page at a time.

```
outpost audit [flags]
```

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--action` | string | | Only entries of this action, such as `secret.set`. |
| `--actor` | string | | Only entries made by this user id. |
| `--since` | string | | Only entries at or after this RFC 3339 time. |
| `--until` | string | | Only entries at or before this RFC 3339 time. |
| `--before` | int | | Only entries older than this entry id, to read the next page. |
| `--limit` | int | 100 | How many entries to read, 1 to 500. |

```sh
outpost audit --action secret.set --since 2026-12-01T00:00:00Z
```

Prints one line per entry, `<id>  <at>  <actor>  <action>  <subject>`, followed by the entry's details as JSON when it has any. Actor and subject are `<kind>:<id>`, or the kind alone for the admin token. When more entries remain the last line is `More entries: --before <id>`; an empty page prints `No entries`. Calls `GET /api/v1/team/audit`, with the flags given as query parameters.

## brief

Shows your brief: what finished, what waits for you and what was spent in the last 24 hours.

```
outpost brief [flags]
outpost brief [command]
```

```sh
outpost brief
```

Prints the brief's text. Calls `GET /api/v1/me/brief`.

### brief set

Sets the local time and time zone of your daily brief, or turns it off.

```
outpost brief set [flags]
```

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--time` | string | | The local time, `HH:MM`. |
| `--tz` | string | | The time zone, such as `Europe/Berlin`. |
| `--off` | bool | false | Turn the brief off. Excludes `--time`. |

```sh
outpost brief set --time 08:30 --tz Europe/Berlin
```

Prints `brief at <time> <zone>`, or `brief off (<zone>)`. Calls `PATCH /api/v1/me/brief`.

## decide

Answers a decision with one of its options.

```
outpost decide <id> <option> [flags]
```

Arguments: `<id>`, the decision's id; `<option>`, one of its options as [`decisions show`](#decisions-show) lists them.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--comment` | string | | A comment, at most 2000 characters. |
| `--record` | string | | Also record the answer as a rule: `adr`, `steering` or `decision`. |

```sh
outpost decide 51b0f2d4 approve --comment "Keep the old endpoint for a release"
```

Prints `decided <id>: <option>`, then `rule <id>: <path>` when a rule was recorded. Calls `POST /api/v1/decisions/<id>/answer`.

## decisions

Shows decisions.

```
outpost decisions [command]
```

### decisions show

Shows a decision addressed to you or of your task.

```
outpost decisions show <id> [flags]
```

Arguments: `<id>`, the decision's id.

```sh
outpost decisions show 51b0f2d4
```

Prints the decision's title, then `<state> options: <option>, <option>`. Calls `GET /api/v1/decisions/<id>`.

## events

Follows the events you may see until interrupted: tasks created, changing state and archived, workspace states, items and more.

```
outpost events [flags]
```

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--after` | string | | Print the events after this event id, instead of only new ones. |
| `--task` | int | | Print only this task's events. |

```sh
outpost events --task 12
```

Prints each event as one JSON object per line, `{id, at, type, task_number | workspace_id, data}`, whatever `--json` says. When the server ends the stream the command connects again after 1 second, from the last event it printed. A stream the server refuses prints the API's error and exits 1; a server it cannot reach at the first connection exits 2. Ctrl-C ends it with exit code 0. Reads `GET /api/v1/events` as a server-sent event stream.

## guard

Holds an agent's tool call until Outpost allows it. The agent's `PreToolUse` hook runs it inside a task's container; it needs no API key.

```
outpost guard [flags]
outpost guard [command]
```

It reads the hook's input on standard input, sends it to `POST <session URL>/api/v1/tasks/<task>/guard` with the session's token from `$HOME/.outpost/token`, waits for the verdict and prints the hook's answer as one JSON line:

```json
{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","permissionDecisionReason":"allowed by <who>"}}
```

`permissionDecision` is `allow` or `deny`. A server that cannot be reached or answers 5xx is tried again every 5 seconds for 60 seconds, then the call is denied with `Outpost could not be reached: <reason>`; a 401 is denied with `the session ended`. The guard exits 0 either way.

It reads these settings from its environment, else from `KEY=VALUE` lines in `$HOME/.outpost/session.env`:

| Variable | Default | Meaning |
|---|---|---|
| `OUTPOST_SESSION_URL` | | The URL the session reaches the server at. |
| `OUTPOST_TASK` | | The task's number. |
| `OUTPOST_GUARD_RETRY_WINDOW` | 60s | How long an unreachable server is tried again. |
| `OUTPOST_GUARD_RETRY_EVERY` | 5s | The pause between tries. |
| `OUTPOST_GUARD_POLL_WAIT` | 60s | How long each poll for the verdict waits. |
| `OUTPOST_PREV_HOOKS` | | The repository's previous hooks directory, for `guard pre-push`. |

The durations are Go durations such as `90s` or `2m`. The guard reaches the server directly, ignoring the session's proxy variables.

### guard pre-push

Checks a push with Outpost. git's pre-push hook runs it with the remote's name and URL.

```
outpost guard pre-push <remote> <url> [flags]
```

Arguments: `<remote>` and `<url>`, as git passes them.

It reads the lines git writes on standard input, `<local ref> <local sha> <remote ref> <remote sha>`, and asks Outpost about all of them in one call. When Outpost allows the push it runs the executable `pre-push` hook in `OUTPOST_PREV_HOOKS`, if there is one, with the same arguments and input, and exits with that hook's code; otherwise it exits 0. A refused push prints `outpost: push to <branch> refused` and `outpost: <reason>` on standard error and exits 1.

## inbox

Shows the requests and decisions that need you, and those you wait on.

```
outpost inbox [flags]
```

```sh
outpost inbox
```

Prints the heading `Needs you`, then one line per request or decision, `<id> <type> task <n>: <text>` (`item <n>` for an item's); then the heading `Waiting on` and its lines, each ending `(waiting on <username>)`. Calls `GET /api/v1/me/inbox`.

## invites

Accepts an invite to the team. A person who is not yet a member signs in with [`login`](#login) first.

```
outpost invites [command]
```

### invites accept

Joins the team with an invite's token.

```
outpost invites accept <token> [flags]
```

Arguments: `<token>`, the token [`team invites create`](#team-invites-create) printed.

```sh
outpost invites accept 9QW2xK7mVb4nZr1s
```

Prints `Joined team <name> (<id>) as <role>`. Calls `POST /api/v1/invites/<token>/accept`.

## items

Creates work items and follows them through planning, implementation and landing. An item is named by its number. Every subcommand that answers an item prints it as one line, `<n> <state> <title>`, ending `(<hold>)` when the item is held.

```
outpost items [command]
```

### items abandon

Abandons item n, cancelling its requests and decisions.

```
outpost items abandon <n> [flags]
```

Arguments: `<n>`, the item's number.

```sh
outpost items abandon 4
```

Prints the item's line. Calls `POST /api/v1/items/<n>/abandon`.

### items create

Creates a work item on a workspace. Its source is exactly one of `--text-file` (with `--title`), `--issue`, an issue of the workspace's hub, and `--package`, a package active on the default branch.

```
outpost items create <workspace> [flags]
```

Arguments: `<workspace>`, the workspace's id or name.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--kind` | string | | `feature`, `defect` or `change`. |
| `--text-file` | string | | The file holding what the item asks for; its content is sent as the item's text. |
| `--title` | string | | The item's title, with `--text-file`. |
| `--issue` | int | | The number of an issue of the workspace's hub. |
| `--package` | string | | The number of a package active on the default branch. |
| `--for` | string | | Create the item for this member, offered to them; it plans once they accept. |
| `--no-plan` | bool | false | Create the item `new`, without starting its planning. |
| `--no-plan-approval` | bool | false | Make the plan ready without the owner's decision when the reviewer agrees. |

```sh
outpost items create app --kind defect --title "Flaky login test" --text-file login.md
```

Prints the item's line. None or more than one source exits 2 with `give exactly one of --text-file, --issue and --package`, before any request; so does a text file that cannot be read. Calls `POST /api/v1/items`.

### items give-back

Gives item n, which you took over, back to Outpost.

```
outpost items give-back <n> [flags]
```

Arguments: `<n>`, the item's number.

```sh
outpost items give-back 4
```

Prints the item's line. Calls `POST /api/v1/items/<n>/give-back`.

### items implement

Starts implementing ready item n.

```
outpost items implement <n> [flags]
```

Arguments: `<n>`, the item's number.

```sh
outpost items implement 4
```

Prints `item <n> <state>`. Calls `POST /api/v1/items/<n>/implement`.

### items import

Creates a work item from an issue of the workspace's hub.

```
outpost items import <workspace> <issue> [flags]
```

Arguments: `<workspace>`, the workspace's id or name; `<issue>`, the issue's number.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--kind` | string | | `feature`, `defect` or `change`. |
| `--no-plan` | bool | false | Create the item `new`, without starting its planning. |
| `--no-plan-approval` | bool | false | Make the plan ready without the owner's decision when the reviewer agrees. |

```sh
outpost items import app 128 --kind feature
```

Prints the item's line. An issue that is not a positive number exits 2 with `the issue must be a number`. Calls `POST /api/v1/items`.

### items land

Lands item n now, or says which condition keeps it from landing.

```
outpost items land <n> [flags]
```

Arguments: `<n>`, the item's number.

```sh
outpost items land 4
```

Prints `item <n> <state>`. An item that cannot land exits 1 with the first unmet condition as the error's message. Calls `POST /api/v1/items/<n>/land`.

### items list

Lists the work items, newest first.

```
outpost items list [flags]
```

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--state` | string | | Only items in this state. |
| `--workspace` | string | | Only items of this workspace, by id or name. |
| `--mine` | bool | false | Only your items. |

```sh
outpost items list --workspace app --mine
```

Prints one item line per item, and nothing when there are none. Calls `GET /api/v1/items`, with the flags given as query parameters.

### items note

Leaves a note for item n's next session.

```
outpost items note <n> <text> [flags]
```

Arguments: `<n>`, the item's number; `<text>`, the note.

```sh
outpost items note 4 "The fixture data moved to testdata/"
```

Prints `Noted on item <n>: <id> (<state>)`. Calls `POST /api/v1/items/<n>/notes`.

### items offer

Offers item n to a member, by username or id; it is theirs once they accept in their inbox.

```
outpost items offer <n> <member> [flags]
```

Arguments: `<n>`, the item's number; `<member>`, a username or user id.

```sh
outpost items offer 4 alice
```

Prints `offer <id> sent to <username>`. [`offers withdraw`](#offers-withdraw) takes it back. Calls `POST /api/v1/items/<n>/offer`.

### items pause

Pauses item n: no session of it starts until it is resumed.

```
outpost items pause <n> [flags]
```

Arguments: `<n>`, the item's number.

```sh
outpost items pause 4
```

Prints the item's line. Calls `POST /api/v1/items/<n>/pause`.

### items plan

Starts planning new item n, one created with `--no-plan`.

```
outpost items plan <n> [flags]
```

Arguments: `<n>`, the item's number.

```sh
outpost items plan 4
```

Prints the item's line. Calls `POST /api/v1/items/<n>/plan`.

### items reassign

Gives item n to another member, by id or username. An Admin only.

```
outpost items reassign <n> <member> [flags]
```

Arguments: `<n>`, the item's number; `<member>`, a username or user id.

```sh
outpost items reassign 4 bob
```

Prints the item's line. Calls `PATCH /api/v1/items/<n>`.

### items resume

Resumes paused item n.

```
outpost items resume <n> [flags]
```

Arguments: `<n>`, the item's number.

```sh
outpost items resume 4
```

Prints the item's line. Calls `POST /api/v1/items/<n>/resume`.

### items show

Shows item n.

```
outpost items show <n> [flags]
```

Arguments: `<n>`, the item's number.

```sh
outpost items show 4
```

Prints the item's line; `--json` prints the whole item. Calls `GET /api/v1/items/<n>`.

### items takeover

Takes item n over: its session stops and its branch is yours to push until [`items give-back`](#items-give-back).

```
outpost items takeover <n> [flags]
```

Arguments: `<n>`, the item's number.

```sh
outpost items takeover 4
```

Prints the command that sends your work to the item's branch, `git push <remote> HEAD:<branch>`. Calls `POST /api/v1/items/<n>/takeover`.

### items thread

Shows item n's notices and notes in order.

```
outpost items thread <n> [flags]
```

Arguments: `<n>`, the item's number.

```sh
outpost items thread 4
```

Prints one entry per line, `<created_at>  <type> <author>: <text>`, the author `Outpost` for the server's own notices. Calls `GET /api/v1/items/<n>/thread`.

### items versions

Lists item n's versions with their gate and review.

```
outpost items versions <n> [flags]
```

Arguments: `<n>`, the item's number.

```sh
outpost items versions 4
```

Prints one line per version, `<version> <sha> gate <gate> review <review>`, the commit cut to 7 characters. Calls `GET /api/v1/items/<n>/versions`.

## keys

Manages your API keys: the key a CLI signs in with. It always prints JSON.

```
outpost keys [command]
```

### keys list

Lists all API keys of the signed-in user.

```
outpost keys list [flags]
```

```sh
outpost keys list
```

Prints the list of keys as JSON. Calls `GET /api/v1/user/keys`.

### keys refresh

Rotates the current API key: a new secret, the same key id. The key id is the part of the current key before its last `_`.

```
outpost keys refresh [flags]
```

```sh
outpost keys refresh
```

Prints the new key as JSON and `API key refreshed` on standard error. The old key stops working. The new key is written to `config.toml` in the current working directory, not to `$AK_CONFIG_DIR/config.toml`, and that file's `ca_file` is left empty; store the new key with `outpost login --api-key -`. Calls `POST /api/v1/user/keys/<key id>/refresh`.

### keys revoke

Invalidates the current API key immediately.

```
outpost keys revoke [flags]
```

```sh
outpost keys revoke
```

Prints the server's answer as JSON and, on standard error, a line telling you to log in again (it names the library's own program, `akc`; the command is `outpost login`). Like `keys refresh`, it writes the cleared settings to `config.toml` in the current working directory, so `$AK_CONFIG_DIR/config.toml` still holds the revoked key until the next `login`. Calls `DELETE /api/v1/user/keys/<key id>`.

## login

Signs in through the browser, or with an API key you already have, and stores the credentials in `config.toml`.

```
outpost login [flags]
```

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--provider` | string | the server's only provider, or `github` when the server lists several | The OAuth provider to sign in with. |
| `--expires` | int | 90 | The new key's expiry in days: 0, 30, 60 or 90. Browser sign-in only. |
| `--api-key` | string | | An API key for non-interactive sign-in; `-` reads it from standard input. |

`login` takes `--endpoint-url` and `--ca-file` like every command, and reads the endpoint from `AK_ENDPOINT_URL` or `config.toml` when the flag is absent.

```sh
outpost login --endpoint-url https://outpost.example.com --provider google
```

The browser sign-in reads the server's providers from `GET /api/v1/auth/providers`, opens the provider's page in the browser (`open` on macOS, `xdg-open` on Linux; otherwise it prints `Open this URL in your browser: <url>` on standard error) and waits 120 seconds for the provider to call back to a listener on `127.0.0.1`. It then exchanges the code at `POST /api/v1/auth/callback`. With several providers and no `github` among them, `--provider` is required. With `--api-key` it checks the key with `GET /api/v1/user` instead.

On success it writes `endpoint_url`, `user_id`, `api_key` and `ca_file` (as an absolute path) to `config.toml`, prints the user as JSON and `Logged in as <username>` on standard error. Every failure exits 2.

## notifications

Shows and changes how you are notified: in the browser, per notification type, and by webhook. The types are `request`, `decision`, `answer`, `workspace_red`, `workspace_held` and `checkin_failed`.

```
outpost notifications [command]
```

Both subcommands print the settings the same way: `<type> browser on|off` for each type, then `webhook <url> <types>` or `webhook none`, and for a new webhook `secret <secret> (shown once: it signs each delivery)`.

### notifications set

Changes your notification settings in one request.

```
outpost notifications set [flags]
```

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--browser-on` | strings | | Types the browser shows, comma-separated. |
| `--browser-off` | strings | | Types the browser does not show, comma-separated. |
| `--webhook` | string | | The webhook's URL; a new URL answers its signing secret once. |
| `--types` | strings | | The types the webhook takes, comma-separated. Alone, it changes the stored webhook's types. |
| `--no-webhook` | bool | false | Remove the webhook. Excludes `--webhook` and `--types`. |

```sh
outpost notifications set --webhook https://hooks.example.com/outpost --types request,decision --browser-off answer
```

Prints the settings as they are after the change. Calls `PATCH /api/v1/me/notifications`.

### notifications show

Shows your notification settings.

```
outpost notifications show [flags]
```

```sh
outpost notifications show
```

Prints the settings. Calls `GET /api/v1/me/notifications`.

## offers

Takes back offers of your work that [`tasks offer`](#tasks-offer) and [`items offer`](#items-offer) made.

```
outpost offers [command]
```

### offers withdraw

Withdraws an open offer you made.

```
outpost offers withdraw <id> [flags]
```

Arguments: `<id>`, the offer's id that `offer` printed.

```sh
outpost offers withdraw 0c9e4b7a
```

Prints `offer <id> withdrawn`. Calls `POST /api/v1/offers/<id>/withdraw`.

## rules

Lands the rules your answers recorded with `--record`.

```
outpost rules [command]
```

### rules land

Lands an approved rule, or pushes a landed one again.

```
outpost rules land <id> [flags]
```

Arguments: `<id>`, the rule's id that `answer` or `decide` printed.

```sh
outpost rules land 2a7f9c10
```

Prints `rule <id> <state>`. Calls `POST /api/v1/rules/<id>/land`.

## secrets

Sets, lists and deletes your personal secrets. A personal secret reaches every session of yours, and wins over a team secret of the same name.

```
outpost secrets [command]
```

### secrets delete

Deletes a secret.

```
outpost secrets delete <name> [flags]
```

Arguments: `<name>`, the secret's name.

```sh
outpost secrets delete NPM_TOKEN
```

Prints `Deleted secret <name>`. Calls `DELETE /api/v1/me/secrets/<name>`.

### secrets list

Lists the names of your personal secrets, never their values.

```
outpost secrets list [flags]
```

```sh
outpost secrets list
```

Prints `<name>  updated <updated_at>` per secret, or `No secrets`. Calls `GET /api/v1/me/secrets`.

### secrets set

Sets a secret. The value is read from standard input, or from `--from-file`, and replaces an existing one.

```
outpost secrets set <name> [flags]
```

Arguments: `<name>`, the secret's name, such as `NPM_TOKEN`.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--from-file` | string | | Read the value from this file instead of standard input. |

```sh
printf '%s' "$NPM_TOKEN" | outpost secrets set NPM_TOKEN
```

Prints `Set secret <name>`. An empty value exits 2 with `no value on stdin` or `<file>: empty file`. Calls `PUT /api/v1/me/secrets/<name>`.

## serve

Starts the Outpost server. It needs no API key and runs until it receives SIGINT or SIGTERM.

```
outpost serve [flags]
```

Each flag falls back to its environment variable, then to its default; an empty flag or variable counts as unset.

| Flag | Type | Environment | Default | Meaning |
|---|---|---|---|---|
| `--admin-email` | string | `OUTPOST_ADMIN_EMAIL` | | The bootstrap admin's email; required on the first start. |
| `--team-name` | string | `OUTPOST_TEAM_NAME` | `team` | The name of the team created on the first start. |
| `--engine-socket` | string | `OUTPOST_ENGINE_SOCKET`, else `CONTAINER_HOST` | `unix:///run/podman/podman.sock` | The container engine's socket, `unix:///path` or `tcp://host:port`. |
| `--task-cpus` | float | `OUTPOST_TASK_CPUS` | 2 | CPUs of each task's container. |
| `--task-memory-mb` | int | `OUTPOST_TASK_MEMORY_MB` | 4096 | Memory of each task's container in MiB. |
| `--max-awake` | int | `OUTPOST_MAX_AWAKE` | 40 | How many tasks may have a running container at once. |
| `--spawns-per-day` | int | `OUTPOST_SPAWNS_PER_DAY` | 50 | How many children the team's tasks may spawn in a UTC day; 0 is the default, a negative value is refused. |
| `--session-url` | string | `OUTPOST_SESSION_URL` | `http://host.containers.internal:<port>` | The URL task sessions reach the server at. |
| `--task-network` | string | `OUTPOST_TASK_NETWORK` | `outpost` | The container network task containers join, on which the server reaches their services. |
| `--notify-command` | string | `OUTPOST_NOTIFY_COMMAND` | | A command run with `sh -c` for each workspace turning red or held and each decision, the event as JSON on its standard input. |
| `--egress-addr` | string | `OUTPOST_EGRESS_ADDR` | `:3128` | The address of the egress proxy that auto sessions' programs reach the network through. |
| `--proxy-gitlab-host` | string, repeatable | `OUTPOST_PROXY_GITLAB_HOSTS`, comma-separated | | A self-managed GitLab host the egress proxy gives `GITLAB_TOKEN` to besides `gitlab.com`. |

```sh
outpost serve --admin-email you@example.com --team-name acme
```

The first start creates the team and prints the bootstrap admin token once, alone on one line of standard output; later starts print none and ignore `--team-name`. A variable that should be a number and is not, such as `OUTPOST_TASK_CPUS=two`, and any other failure before the server listens, prints its message alone on standard error and exits 1. A container engine that does not answer within 5 seconds is logged as a warning, and the server serves anyway.

The listening address, the database, sign-in providers and the secret key come from the server's `config.toml` and data directory, not from flags. [Configuration](configuration.md#server-flags-and-environment-variables) describes them and every variable above in full.

## session-preview

Shows the account and the secret names a session of yours for an agent would receive, without starting anything.

```
outpost session-preview [flags]
```

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--agent` | string | | The session's agent: `claude-code` or `codex`. |
| `--workspace` | string | | The session's workspace, by id or name; none for a session in no workspace. |

```sh
outpost session-preview --agent claude-code --workspace app
```

Prints `Account: <id>  <agent>  <kind>  <name> (<source>)`, the source `own` or `team`, then `Secrets: <name>, <name>` or `Secrets: none`. Calls `GET /api/v1/me/session-preview?agent=<agent>&workspace=<workspace>`.

## stats

Shows the team's numbers over the last days, for the whole team or one workspace.

```
outpost stats [workspace] [flags]
```

Arguments: `[workspace]`, optional, a workspace's id or name.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--days` | int | 7 | How many days back, 1 to 90. Always sent. |

```sh
outpost stats app --days 30
```

Prints `tasks created`, `tasks finished`, `items created`, `items done`, `items abandoned`, `items reverted` and `landings`, each as `<name>: <count>`, then `tokens: <input> in, <output> out` and one `<username>: <tokens> tokens` line per member. Calls `GET /api/v1/stats?workspace=<workspace>&days=<days>`.

## tasks

Creates and drives agent tasks. A task is one agent session on its own branch, `outpost/<n>`, in its own container, named by its number.

```
outpost tasks [command]
```

`tasks create`, `tasks show` and `tasks archive` print a task as a block:

```
Task 12: Make the login test deterministic
  State:     running
  Workspace: app, branch outpost/12 from main
  Agent:     claude-code, model sonnet
  Created:   2026-12-22T09:14:03Z
  Script:    .agents/setup, exit code 0
```

A failed task's state is followed by the first line of its failure. `Archived:` and `Files deleted:` lines appear when they apply, and one `Script:` line per script the task's last start ran.

### tasks archive

Archives task n: stops its container and keeps its record.

```
outpost tasks archive <n> [flags]
```

Arguments: `<n>`, the task's number.

```sh
outpost tasks archive 12
```

Prints the task's block under `Archived task <n>: <title>`. Calls `POST /api/v1/tasks/<n>/archive`.

### tasks checkin

Schedules a check-in of task n: a message to its agent `--in` minutes from now or `--at` a time, repeating `--every` minutes when given.

```
outpost tasks checkin <n> [flags]
```

Arguments: `<n>`, the task's number.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--in` | int | | Minutes from now. |
| `--at` | string | | The time, RFC 3339. |
| `--every` | int | | Repeat every this many minutes, at least 5. |
| `--until` | string | 7 days from now | Repeat until this time, RFC 3339. |
| `--note` | string | | The note the agent receives. |

```sh
outpost tasks checkin 12 --in 30 --every 60 --note "Report the CI status"
```

Prints `<id> <next_at>`. Calls `POST /api/v1/tasks/<n>/checkins`.

### tasks checkins

Lists task n's scheduled check-ins.

```
outpost tasks checkins <n> [flags]
```

Arguments: `<n>`, the task's number.

```sh
outpost tasks checkins 12
```

Prints `<id> <next_at> every <m>m <note>` per check-in (`once` instead of `every <m>m` for one that does not repeat), or `No check-ins`. Calls `GET /api/v1/tasks/<n>/checkins`.

### tasks comment

Comments on a line of task n's diff; the agent gets the comment as a message.

```
outpost tasks comment <n> <path:line> <text> [flags]
```

Arguments: `<n>`, the task's number; `<path:line>`, the file and line, split at the last colon; `<text>`, the comment.

```sh
outpost tasks comment 12 internal/auth/login_test.go:48 "Use a fixed clock here"
```

Prints `comment <id> sent`. An argument that is not `PATH:LINE` exits 2 before any request. Calls `POST /api/v1/tasks/<n>/comments`.

### tasks create

Creates a task in a workspace and starts its agent's session on the branch `outpost/<n>`. The prompt is `--prompt`, else standard input up to its end, without one trailing line break.

```
outpost tasks create [flags]
```

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--workspace` | string | | The workspace's id or name. |
| `--agent` | string | | The agent: `claude-code` or `codex`. |
| `--model` | string | | The model the agent runs. |
| `--base` | string | the workspace's default branch | The branch the task starts from. |
| `--title` | string | the prompt's first line | The task's title. |
| `--prompt` | string | | The task's first message; read from standard input when absent. |
| `--mode` | string | `auto` | The permission mode: `auto`, where a reviewer and you check risky actions, or `full`. |
| `--for` | string | | Create the task for this member, offered to them; it starts once they accept. |

```sh
outpost tasks create --workspace app --agent claude-code --model sonnet \
  --prompt "Make the login test deterministic"
```

Prints the task's block under `Created task <n>: <title>`. An empty prompt on standard input exits 2 with `no prompt on stdin`, before any request. Calls `POST /api/v1/tasks`.

### tasks diff

Shows task n's changes against its base branch.

```
outpost tasks diff <n> [flags]
```

Arguments: `<n>`, the task's number.

```sh
outpost tasks diff 12 > task-12.patch
```

Prints the patch, or `No changes from <base>`. A patch over 1 MiB is cut there and followed by `(the patch was cut at 1 MiB)`. Calls `GET /api/v1/tasks/<n>/diff`.

### tasks grant

Gives a member, by username or id, a role on task n.

```
outpost tasks grant <n> <member> [flags]
```

Arguments: `<n>`, the task's number; `<member>`, a username or user id.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--role` | string | | Required. `watcher` or `driver`. |

```sh
outpost tasks grant 12 alice --role driver
```

Prints `task <n>: <member> is <role>`. Calls `PUT /api/v1/tasks/<n>/grants/<member>`.

### tasks list

Lists your tasks, newest first.

```
outpost tasks list [flags]
```

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--shared` | bool | false | List the tasks shared with you, with your role. |

```sh
outpost tasks list --shared
```

Prints one line per task, `<n>  <state>  <workspace>  <branch>  <agent> <model>  <title>`, with `  <role>` added for `--shared`; or `No tasks`, `No tasks shared with you`. Calls `GET /api/v1/tasks` (`?shared=true` with `--shared`).

### tasks note

Leaves a note the agent gets at the start of task n's next session.

```
outpost tasks note <n> <text> [flags]
```

Arguments: `<n>`, the task's number; `<text>`, the note.

```sh
outpost tasks note 12 "The flaky test is in login_test.go"
```

Prints `note <id> waits for the next session`. Calls `POST /api/v1/tasks/<n>/notes`.

### tasks offer

Offers task n to a member, by username or id; it is theirs once they accept in their inbox.

```
outpost tasks offer <n> <member> [flags]
```

Arguments: `<n>`, the task's number; `<member>`, a username or user id.

```sh
outpost tasks offer 12 alice
```

Prints `offer <id> sent to <username>`. [`offers withdraw`](#offers-withdraw) takes it back. Calls `POST /api/v1/tasks/<n>/offer`.

### tasks preview

Opens a preview of the service on a port of task n, valid 8 hours.

```
outpost tasks preview <n> <port> [flags]
```

Arguments: `<n>`, the task's number; `<port>`, the service's port.

```sh
outpost tasks preview 12 3000
```

Prints the preview's full URL, the endpoint followed by the path the server answers. A port that is not a number exits 2. Calls `POST /api/v1/tasks/<n>/previews`.

### tasks promote

Makes a work item of your task n, its text the task's conversation.

```
outpost tasks promote <n> [flags]
```

Arguments: `<n>`, the task's number.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--kind` | string | | `feature`, `defect` or `change`. |
| `--title` | string | | The item's title. |
| `--no-plan` | bool | false | Create the item `new`, without starting its planning. |
| `--no-plan-approval` | bool | false | Make the plan ready without the owner's decision when the reviewer agrees. |

```sh
outpost tasks promote 12 --kind defect --title "Flaky login test"
```

Prints the item as `<n> <state> <title>`. Calls `POST /api/v1/tasks/<n>/promote`.

### tasks reassign

Gives task n, whose owner left the team, to a member. An Admin only.

```
outpost tasks reassign <n> <member> [flags]
```

Arguments: `<n>`, the task's number; `<member>`, a username or user id.

```sh
outpost tasks reassign 12 bob
```

Prints `task <n> is owned by <member>`. Calls `PATCH /api/v1/tasks/<n>`.

### tasks resume

Hands task n, which you took over, back to its agent at the branch's head.

```
outpost tasks resume <n> [flags]
```

Arguments: `<n>`, the task's number.

```sh
outpost tasks resume 12
```

Prints `task <n> resumed`. Calls `POST /api/v1/tasks/<n>/resume`.

### tasks retry

Starts failed task n's session again.

```
outpost tasks retry <n> [flags]
```

Arguments: `<n>`, the task's number.

```sh
outpost tasks retry 12
```

Prints `Retrying task <n>: its session starts again once a container may run`. Calls `POST /api/v1/tasks/<n>/retry`.

### tasks send

Sends a message to task n's agent, for its next turn, or with `--steer` into its current turn.

```
outpost tasks send <n> <text> [flags]
```

Arguments: `<n>`, the task's number; `<text>`, the message.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--steer` | bool | false | Deliver the message to the agent during its current turn. |

```sh
outpost tasks send 12 "Run the whole suite before you push"
```

Prints `Sent message <id> to task <n>: <state>`. A queued message can be taken back with [`tasks withdraw`](#tasks-withdraw). Calls `POST /api/v1/tasks/<n>/messages`.

### tasks services

Lists the services of task n's `.agents/services.yaml`.

```
outpost tasks services <n> [flags]
```

Arguments: `<n>`, the task's number.

```sh
outpost tasks services 12
```

Prints `<name> <port> running|stopped` per service, `-` for a service without a port, or `No services`. Calls `GET /api/v1/tasks/<n>/services`.

### tasks set

Changes task n's settings: its idle timeout and its permission mode.

```
outpost tasks set <n> [flags]
```

Arguments: `<n>`, the task's number.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--idle-timeout` | int | | Minutes idle after its last turn before the task may sleep: 5, 10, 15 or 30. |
| `--mode` | string | | The permission mode: `auto`, where a reviewer and the owner check risky actions, or `full`; it applies from the next turn. |

```sh
outpost tasks set 12 --idle-timeout 30 --mode full
```

Prints `idle timeout <m> minutes` and `task <n>: mode <mode>`, each for the flag given. Neither flag exits 2 with `give --idle-timeout or --mode`. Calls `PATCH /api/v1/tasks/<n>`.

### tasks setup

Runs the repository's `.agents/setup` again in task n's container.

```
outpost tasks setup <n> [flags]
```

Arguments: `<n>`, the task's number.

```sh
outpost tasks setup 12
```

Prints `Running .agents/setup again in task <n>; its outcome goes to the transcript`. Calls `POST /api/v1/tasks/<n>/setup`.

### tasks share

Sets the team's access to task n.

```
outpost tasks share <n> [flags]
```

Arguments: `<n>`, the task's number.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--general` | string | | Required. `private`, `team_watch` or `team_drive`. |

```sh
outpost tasks share 12 --general team_watch
```

Prints `task <n>: general <general>`. Calls `PUT /api/v1/tasks/<n>/access`.

### tasks show

Shows task n: its state, branch, agent and the scripts its last start ran.

```
outpost tasks show <n> [flags]
```

Arguments: `<n>`, the task's number.

```sh
outpost tasks show 12
```

Prints the task's block under `Task <n>: <title>`. Calls `GET /api/v1/tasks/<n>`.

### tasks stop

Stops task n's running turn.

```
outpost tasks stop <n> [flags]
```

Arguments: `<n>`, the task's number.

```sh
outpost tasks stop 12
```

Prints `task <n> stopped`. A task with no turn running exits 1 with `no turn is running`. Calls `POST /api/v1/tasks/<n>/stop`.

### tasks takeover

Takes task n over by hand: its work is pushed to its branch and the agent waits for [`tasks resume`](#tasks-resume).

```
outpost tasks takeover <n> [flags]
```

Arguments: `<n>`, the task's number.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--stop` | bool | false | Stop a running turn first; go on when none is running. |

```sh
outpost tasks takeover 12 --stop
```

Prints the command that sends your work to the task's branch, `git push <remote> HEAD:<branch>`. Calls `POST /api/v1/tasks/<n>/stop` first with `--stop`, then `POST /api/v1/tasks/<n>/takeover`.

### tasks terminal

Opens a shell in task n's container, connected to this terminal until the shell exits.

```
outpost tasks terminal <n> [flags]
```

Arguments: `<n>`, the task's number.

```sh
outpost tasks terminal 12
```

Standard input must be a terminal; otherwise the command exits 2 with `outpost tasks terminal needs a terminal on standard input`. It puts the terminal in raw mode, sends its size at the start and on every resize, and restores the terminal when the shell exits, with exit code 0. A terminal the server refuses exits 1 with the API's error. Calls `POST /api/v1/tasks/<n>/terminal`, then opens the WebSocket at the URL it answers.

### tasks thread

Shows task n's notes, review comments and mentions, oldest first.

```
outpost tasks thread <n> [flags]
```

Arguments: `<n>`, the task's number.

```sh
outpost tasks thread 12
```

Prints one entry per line, `<time> <username> <type>: <text>`, line breaks in the text replaced by spaces; or `No notes, comments or mentions`. Calls `GET /api/v1/tasks/<n>/thread`.

### tasks transcript

Shows a page of task n's transcript.

```
outpost tasks transcript <n> [flags]
```

Arguments: `<n>`, the task's number.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--after` | int | | Show the events after this sequence number. |
| `--limit` | int | 200 | Show at most this many events, 1 to 500. |

```sh
outpost tasks transcript 12 --limit 50
```

Prints one event per line, `<seq>  <at>  <kind>: <text>`, further lines of the text indented by four spaces; or `No events`. The text depends on the kind:

- `user`: the message, prefixed `(steered) ` for a steering message;
- `tool`: the tool's name and its input as JSON, or for its output `output of <tool use id>: <first line> (<k> more lines)`;
- `result`: `done` or `error`, the subtype in parentheses, `after <ms> ms`;
- `script`: `.agents/<name> exited <code>`, then the tail of its output.

When more events follow, the last line is the command that reads them, `More: outpost tasks transcript <n> --after <seq>`. Calls `GET /api/v1/tasks/<n>/transcript`.

### tasks uncheckin

Cancels check-in id of task n.

```
outpost tasks uncheckin <n> <id> [flags]
```

Arguments: `<n>`, the task's number; `<id>`, the check-in's id from [`tasks checkins`](#tasks-checkins).

```sh
outpost tasks uncheckin 12 c41f
```

Prints `cancelled <id>`. Calls `DELETE /api/v1/tasks/<n>/checkins/<id>`.

### tasks ungrant

Takes a member's grant on task n away.

```
outpost tasks ungrant <n> <member> [flags]
```

Arguments: `<n>`, the task's number; `<member>`, a username or user id.

```sh
outpost tasks ungrant 12 alice
```

Prints `task <n>: <member> has no grant`. Calls `DELETE /api/v1/tasks/<n>/grants/<member>`.

### tasks wait-ci

Waits for the CI of a ref's head on the workspace's hub; task n's agent gets the result as a message.

```
outpost tasks wait-ci <n> <ref> [flags]
```

Arguments: `<n>`, the task's number; `<ref>`, a branch or other ref on the hub.

```sh
outpost tasks wait-ci 12 outpost/12
```

Prints `<id> waiting for <ref> at <sha>`, the commit cut to 7 characters. The command returns at once; the server does the waiting. Calls `POST /api/v1/tasks/<n>/ci-waits`.

### tasks withdraw

Withdraws a message of yours still queued for task n.

```
outpost tasks withdraw <n> <message id> [flags]
```

Arguments: `<n>`, the task's number; `<message id>`, the id [`tasks send`](#tasks-send) printed.

```sh
outpost tasks withdraw 12 m-5d2a
```

Prints `Withdrew message <id> from task <n>`. Calls `DELETE /api/v1/tasks/<n>/messages/<message id>`.

## team

Shows and manages the team: its members, invites, the API keys agents may use and the team's secrets.

```
outpost team [command]
```

### team show

Shows the team and its members.

```
outpost team show [flags]
```

```sh
outpost team show
```

Prints `Team <name>`, then one line per member, `<id>  <username>  <email>  <role>`, indented two spaces. Calls `GET /api/v1/team`.

### team invites

Creates, lists and revokes invites.

```
outpost team invites [command]
```

#### team invites create

Creates an invite. Its token and link are shown once.

```
outpost team invites create [flags]
```

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--role` | string | `member` | The role of whoever accepts: `member` or `admin`. |
| `--expires-days` | int | 7 | Days until the invite expires, 1 to 30. |

```sh
outpost team invites create --role admin --expires-days 3
```

Prints four lines:

```
Invite <id> for a <role>, expires <expires_at>
Token: <token>
Link:  <url>
The token is shown only now.
```

The new member accepts with [`invites accept`](#invites-accept) or the link. Calls `POST /api/v1/team/invites`, with each flag only when given.

#### team invites list

Lists the pending invites.

```
outpost team invites list [flags]
```

```sh
outpost team invites list
```

Prints `Invite <id> for a <role>, expires <expires_at>` per invite, or `No pending invites`. Calls `GET /api/v1/team/invites`.

#### team invites revoke

Revokes a pending invite.

```
outpost team invites revoke <id> [flags]
```

Arguments: `<id>`, the invite's id.

```sh
outpost team invites revoke 6e2b0d9f
```

Prints `Revoked invite <id>`. Calls `DELETE /api/v1/team/invites/<id>`.

### team keys

Adds, lists and removes the team's API keys for agents. A member's session uses the team's key for an agent when the member has no account of their own for it.

```
outpost team keys [command]
```

#### team keys add

Adds a team API key. The key is read from standard input, or from `--from-file`.

```
outpost team keys add [flags]
```

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--agent` | string | | The agent the key is for: `claude-code` or `codex`. |
| `--name` | string | | A name for the key, 1 to 64 characters. |
| `--from-file` | string | | Read the key from this file instead of standard input. |

```sh
outpost team keys add --agent codex --name shared-codex --from-file codex.key
```

Prints `Added team key <id>  <agent>  <kind>  <name>`. An empty key exits 2 with `no value on stdin` or `<file>: empty file`. Calls `POST /api/v1/team/keys`.

#### team keys list

Lists the team's API keys, never the keys themselves.

```
outpost team keys list [flags]
```

```sh
outpost team keys list
```

Prints `<id>  <agent>  <kind>  <name>  added <created_at>` per key, or `No team keys`. Calls `GET /api/v1/team/keys`.

#### team keys remove

Removes a team API key.

```
outpost team keys remove <id> [flags]
```

Arguments: `<id>`, the key's id.

```sh
outpost team keys remove 8a41c3e0-77b2-4f0e-9d0c-5b6a7e8f9a10
```

Prints `Removed team key <id>`. Calls `DELETE /api/v1/team/keys/<id>`.

### team members

Changes members' roles and removes members.

```
outpost team members [command]
```

#### team members remove

Removes a member from the team, revoking their keys and tokens.

```
outpost team members remove <id> [flags]
```

Arguments: `<id>`, the member's user id from [`team show`](#team-show).

```sh
outpost team members remove 1d5f7a3c-2e4b-4c6d-8e9f-0a1b2c3d4e5f
```

Prints `Removed member <id> from the team`. Calls `DELETE /api/v1/team/members/<id>`.

#### team members set-role

Gives a member the role `admin` or `member`.

```
outpost team members set-role <id> <role> [flags]
```

Arguments: `<id>`, the member's user id; `<role>`, `admin` or `member`.

```sh
outpost team members set-role 1d5f7a3c-2e4b-4c6d-8e9f-0a1b2c3d4e5f admin
```

Prints `Member <id> (<username>) is now <role>`. Calls `PATCH /api/v1/team/members/<id>`.

### team secrets

Sets, lists and deletes the team's secrets. A team secret reaches the sessions of every workspace, or only of the workspaces it is limited to.

```
outpost team secrets [command]
```

#### team secrets delete

Deletes a secret.

```
outpost team secrets delete <name> [flags]
```

Arguments: `<name>`, the secret's name.

```sh
outpost team secrets delete SENTRY_DSN
```

Prints `Deleted team secret <name>`. Calls `DELETE /api/v1/team/secrets/<name>`.

#### team secrets list

Lists the names of the team's secrets, never their values.

```
outpost team secrets list [flags]
```

```sh
outpost team secrets list
```

Prints `<name>  updated <updated_at>` per secret, or `No secrets`; `--json` also shows each secret's workspaces. Calls `GET /api/v1/team/secrets`.

#### team secrets set

Sets a secret. The value is read from standard input, or from `--from-file`, and replaces an existing one.

```
outpost team secrets set <name> [flags]
```

Arguments: `<name>`, the secret's name.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--from-file` | string | | Read the value from this file instead of standard input. |
| `--workspace` | string, repeatable | every workspace | Limit the secret to this workspace, by id or name; repeat for several. |

```sh
outpost team secrets set SENTRY_DSN --workspace app --workspace api < dsn.txt
```

Prints `Set team secret <name>`. A new secret without `--workspace` reaches every workspace; for an existing secret, leaving out `--workspace` keeps the workspaces it already has. An empty value exits 2 with `no value on stdin` or `<file>: empty file`. Calls `PUT /api/v1/team/secrets/<name>`.

## tokens

Manages your Personal Access Tokens: keys with a chosen set of permissions and an expiry. It always prints JSON.

```
outpost tokens [command]
```

`--permissions` takes a comma-separated list such as `team:read,workspaces:admin`; an empty list exits 2 with `--permissions must not be empty`.

### tokens add

Adds one or more permissions to an existing token without replacing the current set.

```
outpost tokens add <token_id> [flags]
```

Arguments: `<token_id>`, the token's id.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--permissions` | string | | Required. Comma-separated permissions. |

```sh
outpost tokens add 4b7e --permissions team:read
```

Prints the token as JSON. Calls `PATCH /api/v1/user/tokens/<token_id>/permissions`.

### tokens create

Creates a token with a name, permissions and an expiry.

```
outpost tokens create [flags]
```

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--name` | string | | Required. The token's name. |
| `--permissions` | string | | Required. Comma-separated permissions. |
| `--expires` | int | 90 | Expiry in days: 0, 30, 60 or 90. Always sent. |

```sh
outpost tokens create --name ci --permissions team:read --expires 30
```

Prints the token, with its value, as JSON, and on standard error a reminder that the value cannot be retrieved later. Another `--expires` exits 2. Calls `POST /api/v1/user/tokens`.

### tokens list

Lists all your tokens.

```
outpost tokens list [flags]
```

```sh
outpost tokens list
```

Prints the list as JSON. Calls `GET /api/v1/user/tokens`.

### tokens remove

Removes one or more permissions from an existing token without revoking it.

```
outpost tokens remove <token_id> [flags]
```

Arguments: `<token_id>`, the token's id.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--permissions` | string | | Required. Comma-separated permissions. |

```sh
outpost tokens remove 4b7e --permissions workspaces:admin
```

Prints the token as JSON. A token left with no permission is revoked, and `Token <token_id> has been revoked (no permissions remaining)` follows on standard error. Calls `DELETE /api/v1/user/tokens/<token_id>/permissions`.

### tokens replace

Replaces the whole permission set of a token.

```
outpost tokens replace <token_id> [flags]
```

Arguments: `<token_id>`, the token's id.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--permissions` | string | | Required. Comma-separated permissions. |

```sh
outpost tokens replace 4b7e --permissions team:read
```

Prints the token as JSON, with the same revocation line as `tokens remove` when the token ends up revoked. Calls `PUT /api/v1/user/tokens/<token_id>/permissions`.

### tokens revoke

Invalidates a token immediately.

```
outpost tokens revoke <token_id> [flags]
```

Arguments: `<token_id>`, the token's id.

```sh
outpost tokens revoke 4b7e
```

Prints `{}` and `Token <token_id> revoked` on standard error. Calls `DELETE /api/v1/user/tokens/<token_id>`.

### tokens show

Shows a token's metadata.

```
outpost tokens show <token_id> [flags]
```

Arguments: `<token_id>`, the token's id.

```sh
outpost tokens show 4b7e
```

Prints the token as JSON. Calls `GET /api/v1/user/tokens/<token_id>`.

## user

Manages your user profile. It always prints JSON.

```
outpost user [command]
```

### user show

Shows the signed-in user's profile.

```
outpost user show [flags]
```

```sh
outpost user show
```

Prints the user as JSON. Calls `GET /api/v1/user`.

### user update

Updates the signed-in user's display name.

```
outpost user update [flags]
```

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--full-name` | string | | Required. The full display name. |

```sh
outpost user update --full-name "Ada Lovelace"
```

Prints the updated user as JSON. Calls `PATCH /api/v1/user`.

## version

Shows the CLI's version and, when an endpoint is configured, the server's. It needs no API key.

```
outpost version [flags]
```

```sh
outpost version
```

Prints JSON with `cli_version`, `build` and `prefix` (`ak`, the prefix of the configuration directory and the variables), and `server_version` (`go_version`, `build_time`, `commit`, `mount_point`) from the server's `GET /version`. A server that does not answer within 5 seconds leaves `server_version` out and prints `warning: could not reach server: <reason>` on standard error; the exit code stays 0.

## workspaces

Registers and looks after the team's workspaces: the repositories, on their hubs, that tasks and items work in. Registering, changing, rechecking and protecting need the Admin role.

```
outpost workspaces [command]
```

`register`, `show`, `set` and `recheck` print a workspace as a block:

```
Workspace app (b3c1d2e4-5f60-4a7b-8c9d-0e1f2a3b4c5d)
  Hub:        github acme/app, branch main
  State:      green
  Guarantee:  <what the hub's branch protection guarantees>
  Work items: allowed
  Health:     make test (600 s) in ghcr.io/acme/app-dev:latest
  Model:      reviewer opus
```

The hub line ends `at <hub url>` when the workspace has one. A `red` or `held` state is followed by the first line of its reason, and `Work items:` reads `not allowed: <reason>` when items are refused. Further lines appear when they apply: `Paused`, one `Model:` per role (`<model> from <provider>` with a provider), one `Protected:` per protected path (`<glob>, <protection> (<origin>)`), one `Unavailable: <capability>: <reason>` per missing capability, and one `Warning:` per warning.

### workspaces issues

Lists the open issues of a workspace's hub.

```
outpost workspaces issues <workspace> [flags]
```

Arguments: `<workspace>`, the workspace's id or name.

```sh
outpost workspaces issues app
```

Prints `#<number>  <title>  <url>` per issue, or `No open issues`. Calls `GET /api/v1/workspaces/<workspace>/issues`.

### workspaces list

Lists the team's workspaces.

```
outpost workspaces list [flags]
```

```sh
outpost workspaces list
```

Prints `<name>  <id>  <hub>  <state>  work items allowed` per workspace (`no work items` when items are refused), ending `  paused` for a paused one; or `No workspaces`. Calls `GET /api/v1/workspaces`.

### workspaces protect

Protects paths matching a pattern: changes to them wait for a member's approval, or never land.

```
outpost workspaces protect <workspace> <glob> [flags]
```

Arguments: `<workspace>`, the workspace's id or name; `<glob>`, the path pattern, such as `migrations/**`.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--approver` | string | | The id of the member whose approval changes to these paths wait for. |
| `--block` | bool | false | Never land changes to these paths. Excludes `--approver`. |

```sh
outpost workspaces protect app 'migrations/**' --approver 1d5f7a3c-2e4b-4c6d-8e9f-0a1b2c3d4e5f
```

Prints `Protected <glob> in workspace <workspace>: <protection>`, the protection `never lands`, `waits for <approver id>` or `waits for Outpost's checks`. Calls `POST /api/v1/workspaces/<workspace>/protected`.

### workspaces recheck

Runs a workspace's four checks again (`reachable`, `default_branch`, `health`, `policy`) and sets its state from them.

```
outpost workspaces recheck <workspace> [flags]
```

Arguments: `<workspace>`, the workspace's id or name.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--health-timeout` | int | 600 | The workspace's health timeout in seconds; the command waits this plus 120 seconds for the answer. |

```sh
outpost workspaces recheck app --health-timeout 1200
```

`--health-timeout` only sets how long the command waits; it is not sent, and the server runs the health command with the workspace's stored timeout. Prints the workspace's block under `Rechecked workspace <name> (<id>)`. Calls `POST /api/v1/workspaces/<workspace>/recheck`.

### workspaces register

Registers a workspace after its four checks pass. The hub's credential is read from `--credential-file` or standard input, without one trailing line break.

```
outpost workspaces register <name> [flags]
```

Arguments: `<name>`, the workspace's name.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--hub` | string | | The repository's hub: `parley`, `github`, `gitlab` or `git`. |
| `--repo` | string | | The repository: a Parley workspace's slug, `owner/name` on GitHub, the URL of a plain Git repository. |
| `--hub-url` | string | `https://api.github.com` | The URL of the Parley hub, or GitHub's API base URL. |
| `--default-branch` | string | | The branch work lands on. |
| `--health` | string | | The health command, run with `sh -c` in the repository on the default branch. |
| `--health-timeout` | int | 600 | Seconds the health command may run. |
| `--image` | string | | The container image the health command runs in; it must hold `git` and `sh`. |
| `--adopt-policy` | bool | false | Add Outpost's checks to the Parley hub's landing policy. |
| `--accept-weak-policy` | bool | false | Register a GitHub repository whose branch protection lacks Outpost's checks, or a GitLab project. |
| `--protect` | string, repeatable | | Protect paths matching GLOB until the member APPROVER approves, as `GLOB=APPROVER`. |
| `--protect-block` | string, repeatable | | Never land changes to paths matching GLOB. |
| `--credential-file` | string | | Read the hub's credential from this file instead of standard input. |

```sh
echo "$GITHUB_TOKEN" | outpost workspaces register app --hub github \
  --repo acme/app --default-branch main --health 'make test' \
  --image ghcr.io/acme/app-dev:latest
```

Parley, GitHub and GitLab need a credential: an empty one exits 2 with `no credential on stdin` or `<file>: empty file`, before any request. For a plain Git hub standard input is read only when it is not a terminal, and an empty credential registers the repository without one. A `--protect` value without `=` or with an empty side exits 2. The command waits for the answer up to the health timeout plus 120 seconds. Prints the workspace's block under `Registered workspace <name> (<id>)`. Calls `POST /api/v1/workspaces`.

### workspaces set

Changes a workspace's models, health command, image or allowed hosts, or pauses it. Only the flags given are sent.

```
outpost workspaces set <workspace> [flags]
```

Arguments: `<workspace>`, the workspace's id or name.

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--model` | string, repeatable | | The model of a role (`planner`, `implementer`, `reviewer`), as `ROLE=MODEL[@PROVIDER]`. |
| `--health` | string | | The health command, run with `sh -c` in the repository on the default branch. |
| `--health-timeout` | int | 600 | Seconds the health command may run. |
| `--image` | string | | The container image the workspace's containers run. |
| `--allowed-hosts` | string | | The hosts the workspace's tasks may reach beyond the defaults, comma-separated host names or `*.domain`; empty for none. |
| `--paused` | bool | false | Pause the workspace. |
| `--resumed` | bool | false | Resume a paused workspace. Excludes `--paused`. |

```sh
outpost workspaces set app --model reviewer=opus --allowed-hosts registry.npmjs.org,'*.githubusercontent.com'
```

Prints the workspace's block under `Changed workspace <name> (<id>)`; with `--allowed-hosts` alone, `workspace <workspace>: allowed hosts <host>, <host>`. A `--model` value not of the form `ROLE=MODEL[@PROVIDER]` exits 2. Calls `PATCH /api/v1/workspaces/<workspace>`.

### workspaces show

Shows a workspace: its state, guarantee, capabilities and protected paths.

```
outpost workspaces show <workspace> [flags]
```

Arguments: `<workspace>`, the workspace's id or name.

```sh
outpost workspaces show app
```

Prints the workspace's block under `Workspace <name> (<id>)`. Calls `GET /api/v1/workspaces/<workspace>`.

### workspaces unprotect

Removes the rule Outpost wrote for a path pattern. Rules of a Parley policy itself are not Outpost's to remove.

```
outpost workspaces unprotect <workspace> <glob> [flags]
```

Arguments: `<workspace>`, the workspace's id or name; `<glob>`, the pattern as it was protected.

```sh
outpost workspaces unprotect app 'migrations/**'
```

Prints `Removed the protection of <glob> from workspace <workspace>`. Calls `DELETE /api/v1/workspaces/<workspace>/protected?glob=<glob>`.

# Sandbox and credentials

Every agent runs without asking permission inside its container, so the
container and what it can reach are the boundary. Three things keep a session
inside it: the permission mode decides which risky actions wait for a check,
the guard and the egress proxy enforce it, and credentials stay on the server
as placeholders the proxy fills in.

- [The container](#the-container)
- [Permission modes](#permission-modes)
- [Risky actions](#risky-actions)
- [Hosts a task may reach](#hosts-a-task-may-reach)
- [The reviewer, then the owner](#the-reviewer-then-the-owner)
- [The guard](#the-guard)
- [The egress proxy](#the-egress-proxy)
- [Credentials](#credentials)
- [The proxy's certificate authority](#the-proxys-certificate-authority)
- [Codex's ChatGPT login](#codexs-chatgpt-login)

## The container

Each task runs in one container from the workspace's image, with the server's
CPU and memory limits, in a user namespace of its own: root inside is an
unprivileged user on the host. The container is not privileged, has no added
capability, and mounts nothing but its own volume at `/outpost`. Scripts and
the agent run as uid 1000 with `HOME=/outpost/home`; the repository is
`/outpost/repo`.

## Permission modes

| Mode | Agents | Risky actions |
|---|---|---|
| `auto` | Claude Code (the default) | Each one is held until the reviewer or the owner allows it |
| `full` | Claude Code; the only mode of Codex | None is checked |

Set the mode when creating a task or later with `outpost tasks set <n> --mode
full`; the change applies from the next turn. A session's own token cannot
change it.

## Risky actions

A tool call is risky when it is:

- **a push**: a `git push`, a `git config` write, `git -c`, or a change of a
  remote;
- **a network action**: a request to a host the task may not reach;
- **a write**: a file written outside `/outpost/repo`, its `.git` and
  `.claude` counting as outside. A path or `cd` that is not a literal counts
  as a write outside.

Everything else runs at once.

## Hosts a task may reach

- `api.anthropic.com` and `api.openai.com`;
- the host of the workspace's clone URL and, for Parley, GitHub and GitLab, of
  its hub URL (a GitHub workspace allows `github.com` and `api.github.com`);
- the host of the session URL;
- the workspace's `allowed_hosts` (`outpost workspaces set <ws>
  --allowed-hosts pypi.org,*.npmjs.org`, at most 100);
- each host allowed for the task since.

## The reviewer, then the owner

A held action goes to the workspace's reviewer model (`models.reviewer`, a
Claude model). It runs in the task's container, in an empty directory, on the
owner's own Claude Code account, with a configuration directory of its own so
nothing the agent wrote reaches it, and has 60 seconds.

When the reviewer allows, the action runs. Otherwise the owner gets a confirm
request in their inbox, `Allow <kind>: <summary>?`, with the reviewer's reason
or why there was none (no reviewer model set, the model is not a Claude model,
the owner has no Claude Code account, no answer within a minute). `yes` allows
the action; `no` refuses it with the reason. An allowed network action allows
its host to the task from then on.

When the task is archived or fails, its undecided actions are refused with
`the task ended`; when the session ends, with `the session ended`.

Each risky action appears in the transcript as `guard` events: held, asked,
then allowed or refused, with who decided and why.

## The guard

Every Claude Code tool call first runs `outpost guard` through Claude Code's
`PreToolUse` hook. The guard posts the call to the server, which answers
`allowed` (by the mode, or because the call is not risky) or `held`, and waits
for a held call to be allowed or refused. A guard that cannot run denies the
call with `outpost: the guard could not run`; a server it cannot reach is
retried every 5 seconds for 60 seconds, then the call is denied.

Each push also runs `outpost guard pre-push` through git's hooks: pushing a
ref other than the task's own branch to `origin`, or deleting one, is a risky
action. A refused push prints `outpost: push to <branch> refused` and exits 1;
an allowed push runs the repository's own `pre-push` hook.

Codex runs only in `full`, so the guard applies to Claude Code sessions.

## The egress proxy

The agent, `.agents/resume`, the services and the terminal get `HTTP_PROXY`
and `HTTPS_PROXY` pointing at the server's egress proxy, with credentials of
their task, and `NO_PROXY=localhost,127.0.0.1`. `.agents/setup` and the clone
get none.

- In `full` every host passes.
- In `auto` a host the task may reach passes. Any other is a network action,
  held for the reviewer; when the reviewer does not allow it, the proxy
  answers 403 `outpost: <host> is not allowed for task <n>; request <id> asks
  <username>`, and the program can try again once the owner answers yes.
- The proxy never connects to a loopback, link-local (such as
  `169.254.169.254`) or unspecified address, in either mode.
- Wrong credentials, or those of an archived task, get 407 and nothing passes.

A program that ignores the proxy variables reaches the network unchecked: the
container is the boundary.

## Credentials

No credential is ever written into the container. A session gets a
placeholder, `outpost:credential:<NAME>`, in the variable, and the egress
proxy puts the real value in when a request carries the placeholder to a host
the variable is bound to.

| Variables | Bound to |
|---|---|
| `ANTHROPIC_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN` | `api.anthropic.com` |
| `OPENAI_API_KEY`, `CODEX_API_KEY`, `CODEX_ACCESS_TOKEN` | `api.openai.com`, `chatgpt.com` |
| `GEMINI_API_KEY`, `GOOGLE_API_KEY` | `generativelanguage.googleapis.com` |
| `OPENROUTER_API_KEY` | `openrouter.ai` |
| `GH_TOKEN`, `GITHUB_TOKEN` | `github.com`, `api.github.com`, `uploads.github.com` |
| `GITLAB_TOKEN` | `gitlab.com` and each `--proxy-gitlab-host` |

- The agent's own credential reaches it as its placeholder, filled in with
  the account the current turn runs on, so a driver's turn goes out on the
  driver's account.
- A secret named like one of the provider variables above reaches the session
  as its placeholder; every other secret reaches it as its value.
- Only port 443 of a bound host is intercepted. The proxy verifies the host's
  certificate before answering, then replaces a placeholder that is a header's
  whole value, a `Bearer` or `token` credential, or a `Basic` password.
- A placeholder sent to a host it is not bound to is refused with 403
  `credential <NAME> is not for <host>`. Every unbound host is tunnelled
  untouched, so a placeholder sent there leaves as it is.
- The proxy logs no value, placeholder or header.

## The proxy's certificate authority

The first start makes the proxy's CA (ECDSA P-256, valid ten years), stored in
the database with its key encrypted. Each session gets `~/.outpost/ca.pem` and
`~/.outpost/ca-bundle.pem` (the image's bundle with the CA appended), named by
`NODE_EXTRA_CA_CERTS`, `SSL_CERT_FILE`, `REQUESTS_CA_BUNDLE`,
`CURL_CA_BUNDLE` and `GIT_SSL_CAINFO`. An image with no bundle of its own gets
the notice `the image has no CA bundle; only Outpost's CA is trusted`.

## Codex's ChatGPT login

A Codex subscription is the `auth.json` of a ChatGPT login. The container gets
an `auth.json` with the placeholder of `CODEX_ACCESS_TOKEN` and no refresh
token. The server refreshes the login when its access token has less than 5
minutes left and stores the new tokens. When a refresh fails, the session goes
on with the old token and the task is told, at most once an hour, to reconnect
the account.

---
spec_id: "20"
spec_name: "credential_proxy"
title: "Keep agent and provider credentials out of the task container"
status: "archived"
created_at: "2026-12-20T12:33:17Z"
intent_hash: "3c4240b72aa3a7b58c4a8a31fc378b817f977b0aa5bc0c9b9e2e6c1438cc6856"
contract_hash:
  requirements.json: "7d64e304411c4ea6cfdf734ec2e947a8d448995e065f24e0de940f12c07b148f"
  tasks.json: "daf313b92141d697b39a6507bc22d1c2535fdf90a6581073afd629303ea6fffa"
schema_version: 3
source: "https://github.com/agent-fox-dev/outpost/issues/6"
---

# Keep agent and provider credentials out of the task container

## Intent

A task's container runs code the member may not control: the workspace's
scripts, and every tool the agent runs on the repository. Such code must
not be able to read the member's agent credential, or the member's and the
team's credentials for the model and code-hosting providers, and carry them
off. Outpost keeps those credentials on the server and gives the container
only placeholders, which are worth nothing outside the task: Outpost's own
proxy puts the real credential into the requests the container sends to that
credential's own provider, and nowhere else.

## Goals

- No process in a task's container can read the agent's credential
  (Claude Code's API key or OAuth token, Codex's API key or ChatGPT login)
  from its environment, from `/proc/<pid>/environ` or from a file: what it
  finds is a placeholder.
- A member's or team's secret named `GEMINI_API_KEY`, `GOOGLE_API_KEY`,
  `OPENROUTER_API_KEY`, `GH_TOKEN`, `GITHUB_TOKEN` or `GITLAB_TOKEN` reaches
  the session as a placeholder, never as its value.
- A request from the container to a provider's host carries the real
  credential in place of the placeholder, so the agent and its tools work
  as before: the upstream receives exactly the value the member stored.
- A placeholder sent to any other host, or in any place of the request the
  provider does not read credentials from, is never replaced: the real value
  leaves the server only towards its own provider.
- Traffic to hosts no credential is bound to passes through the proxy
  untouched, so package installs and other tools work as before.
- Codex with a ChatGPT login works with no refresh token in the container:
  Outpost refreshes the login on the server and stores the rotated tokens.

## Non-goals

- Denying egress by default, or a per-workspace allow list of hosts: a
  later package; here every host stays reachable.
- Stopping code in the container from *using* a credential through the
  proxy while its task's session lives. The placeholder and the proxy
  credential work only through Outpost's proxy and only until the session
  ends; that use is accepted, as OpenShell accepts it.
- The hub credential of the clone (`04`'s `CloneEnv`): the clone runs before
  any of the workspace's code, in an exec of its own, and keeps its path.
- The session token of `06` (`OUTPOST_TOKEN`), which is already limited to
  its own task and revoked when the session ends.
- Running tasks in OpenShell sandboxes; Outpost keeps its own engine.
- Secrets under other names, and a provider chosen per secret: only the
  names of the table in *Which credentials* become placeholders.
- Substituting placeholders in plain-HTTP traffic: only intercepted HTTPS
  requests have placeholders replaced.
- The egress proxy's listener, its address, its proxy secret and its host
  checks, which `09` specifies and this package reuses.

## Background

Today (`05_task_sessions`, decision 5 and 12) every exec of a task runs as
uid 1000 in one container. `internal/agent/claude.go` `claudeCredential`
puts the account's credential in `ANTHROPIC_API_KEY` or
`CLAUDE_CODE_OAUTH_TOKEN`; `internal/agent/codex.go` puts an API key in
`OPENAI_API_KEY` and `CODEX_API_KEY`, and writes a ChatGPT login whole, its
refresh token included, to `$HOME/.codex/auth.json` (`writeAuth`).
`internal/tasks/runner.go` `secretsFor` gives a member's and the team's
secrets (`internal/secrets` `ForSessionSources`) as plain variables to
`.agents/resume` and the agent, leaving out names `reservedName` reserves.
Anything the repository runs as uid 1000 (`.agents/resume`, a service
`.agents/setup` left running, `make test`, a git hook) can read those
values from `/proc/<agent pid>/environ` or from `auth.json`. Issue #6
records this; a separate uid for the scripts does not close it, because the
agent's own tools run the repository's code as the agent's uid.

OpenShell (`agent-fox-dev/OpenShell`, used by parley) closes the same gap
inside its own sandboxes: a sandbox sees `openshell:resolve:env:<KEY>`
placeholders, its egress goes through a TLS-intercepting proxy that trusts
a sandbox CA, and the proxy swaps a placeholder for the real value only in
the declared header of a request to the credential's bound host. Its Codex
example keeps the ChatGPT refresh token on the gateway and writes the
sandbox an `auth.json` of placeholders (`examples/codex-app-server`).
Outpost adopts that design with its own proxy, in the server, without
OpenShell's runtime.
`09_permission_modes`, which lands before this package, already gives
claude-code sessions an egress proxy in the server (`internal/guard`),
with a per-task proxy secret; this package builds the interception into
that proxy.

The server is started by `outpost serve` (`cmd/outpost/serve.go`), whose
settings are flags with an `OUTPOST_*` variable each. Sealed values go
through `internal/vault`. The tests run sessions on the in-process engine
`internal/engine/enginetest` with the fake agent of
`internal/agent/agenttest`, which records its environment, and on Podman
behind the build tag `podman` (`internal/tasks/podman_test.go`).

## Requirements

### Interception at the egress proxy

`09_permission_modes` gives Outpost an egress proxy (`internal/guard`,
`Options.EgressAddr`, `--egress-addr`), which authenticates each request
with the task's Basic credentials `t<n>:<proxy_secret>`, answers `407`
without them, and lets a host through or holds it by the task's mode. This
package adds one thing to it: after the egress proxy has let a `CONNECT` to
a **bound host** through, it no longer copies the bytes blindly but
intercepts the connection. A `CONNECT` the egress proxy refuses is refused
as before, and nothing of this package runs for it.

For an intercepted `CONNECT`, the proxy answers `200`, terminates TLS with
a leaf certificate for that host name signed by Outpost's CA, opens TLS to
the host with the upstream roots (the system's, replaceable in tests), and
forwards each request of the connection, keeping the connection open for
the next. A bound host that cannot be reached answers the `CONNECT` `502`
with `upstream <host>: <reason>`. A `CONNECT` to a host no credential is
bound to is tunnelled untouched, as `09` does. A plain-HTTP request
(`09`'s absolute-URI form) is forwarded with any placeholder in it
unchanged. The proxy never writes a credential's value, a proxy secret or
a request's header values to the server's log.

The CA is an ECDSA P-256 certificate, valid 10 years, created on the
server's first start, its key stored sealed by the vault in a table of its
own; every later start uses the same CA. A stored CA key counts as a
sealed value, so a server that holds one and has lost its secret key
refuses to start as `03` makes it do for any sealed value.

### The session trusts the proxy

Before the first script of every start of a session, Outpost writes
`/outpost/home/.outpost/ca.pem`, the CA certificate, and
`/outpost/home/.outpost/ca-bundle.pem`: the first of
`/etc/ssl/certs/ca-certificates.crt`, `/etc/pki/tls/certs/ca-bundle.crt`
and `/etc/ssl/cert.pem` that exists in the container, followed by the CA
certificate; both mode 0644. An image with none of the three gets a bundle
of the CA alone, and the task's transcript gets the notice `the image has
no CA bundle; only Outpost's CA is trusted`. The paths searched are a
server option, so tests can point them at files of their own. Which path
exists is decided in the container, by an exec, not on the server.

`.agents/resume`, the services `07` starts, `07`'s terminal and the
agent, of either driver, receive `09`'s proxy variables (`HTTP_PROXY`,
`HTTPS_PROXY`, `http_proxy`, `https_proxy`, `NO_PROXY`, `no_proxy`, with
`09`'s values) and the CA variables: `NODE_EXTRA_CA_CERTS` set to
`/outpost/home/.outpost/ca.pem`, and `SSL_CERT_FILE`, `REQUESTS_CA_BUNDLE`,
`CURL_CA_BUNDLE` and `GIT_SSL_CAINFO` set to
`/outpost/home/.outpost/ca-bundle.pem`. The clone and `.agents/setup`,
which receive no secrets, receive none of these eleven variables. A
member's or team's secret named like one of them is left out with `05`'s
notice (`secret <NAME> is named like a variable Outpost sets; not given`).

### Which credentials

A placeholder is `outpost:credential:<NAME>`, where `<NAME>` is the
variable it stands in for. Each credential is bound to its provider's
hosts, port 443, and to the places of a request the provider reads it from:

| Provider | Hosts | Variables | Places |
|---|---|---|---|
| Anthropic | `api.anthropic.com` | `ANTHROPIC_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`, `REVIEWER_ANTHROPIC_API_KEY`, `REVIEWER_CLAUDE_CODE_OAUTH_TOKEN` | `x-api-key`; `Authorization` |
| OpenAI | `api.openai.com`, `chatgpt.com` | `OPENAI_API_KEY`, `CODEX_API_KEY`, `CODEX_ACCESS_TOKEN` | `Authorization` |
| Google Gemini | `generativelanguage.googleapis.com` | `GEMINI_API_KEY`, `GOOGLE_API_KEY` | `x-goog-api-key`; `Authorization` |
| OpenRouter | `openrouter.ai` | `OPENROUTER_API_KEY` | `Authorization` |
| GitHub | `github.com`, `api.github.com`, `uploads.github.com` | `GH_TOKEN`, `GITHUB_TOKEN` | `Authorization` |
| GitLab | `gitlab.com` and each `--proxy-gitlab-host` | `GITLAB_TOKEN` | `PRIVATE-TOKEN`; `Authorization` |

`--proxy-gitlab-host` (repeatable, or `OUTPOST_PROXY_GITLAB_HOSTS`,
comma-separated, spaces around a name ignored; the flag wins over the
variable) adds hosts of self-managed GitLab instances.

Only port 443 of a bound host is intercepted; a `CONNECT` to another port
is tunnelled untouched. The host a credential is checked against, and the
host a request is sent to, is always the `CONNECT`'s target, whatever the
request's `Host` header says. The upstream's answer is copied to the client
as it arrives, so streamed answers (server-sent events) stream.

In `Authorization` the placeholder is replaced where it is the whole
credential of the `Bearer` or `token` scheme, or the password of `Basic`
(the base64 of `user:placeholder`, re-encoded with the real value); in the
other headers where it is the header's whole value. A placeholder anywhere
else (another header, the path, the query, the body) is forwarded as it is.
A request to a bound host whose replaced places hold a placeholder of a
credential bound to another provider, or of a credential the task does not
have, is answered `403` with the body `credential <NAME> is not for
<host>` and is not forwarded. The upstream's answer is relayed unchanged.

The proxy asks the task's credentials of the runner, by task number and
variable, on every request. The runner answers from the task's account and
the secrets the session was given, and answers nothing for a task that is
archived or failed, so its placeholders are refused from then on.

### Codex with a ChatGPT login

A Codex account of kind `subscription` holds the member's `auth.json`.
When a session starts with it, Outpost writes the container's
`$HOME/.codex/auth.json`, mode 0600, as `{"auth_mode":
"chatgptAuthTokens", "OPENAI_API_KEY": null, "tokens": {"id_token":
<synthesized>, "access_token": "outpost:credential:CODEX_ACCESS_TOKEN",
"refresh_token": "", "account_id": <the login's account id>},
"last_refresh": <now>}`. The synthesized id token is an unsigned JWT
(`alg` `none`) whose payload holds `iss` `https://auth.openai.com`, `aud`
`codex`, `exp` one hour ahead, the real id token's `email`, and its
`https://api.openai.com/auth` claim; its signature part is `placeholder`.
The refresh token and the real access and id tokens are never in the
container. Requests to `api.openai.com` and `chatgpt.com` get the real
access token in `Authorization: Bearer`.

Outpost refreshes the login on the server: before writing the file when
the access token expires in less than 5 minutes (its JWT `exp`; a token
whose `exp` cannot be read counts as expired), and when a proxied request
finds it expiring in less than 5 minutes. A refresh posts
`grant_type=refresh_token`, `client_id=app_EMoamEEZ73f0CkXaXp7hrann` and
the refresh token to `https://auth.openai.com/oauth/token` (reached through
the egress proxy's dialer), and stores the
answer's tokens (a rotated refresh token included) in the account's stored
`auth.json`, keeping its account id and other fields, sealed,
under a lock per account so that two tasks of one account refresh once. A
refresh that fails (an answer other than 200, or no answer in 10 seconds)
stores nothing; the request is forwarded with the old token, and the
task's transcript gets the notice `the ChatGPT login of account <id> could
not be refreshed: <reason>; reconnect the account`, at most once an hour.
An `auth.json` without `tokens.access_token`, `tokens.refresh_token` or
`tokens.account_id` fails the start with `codex login: auth.json lacks
<field>`.

### The agent's credential

The agent receives the placeholder of its credential's variable in place
of the credential: `ANTHROPIC_API_KEY` or `CLAUDE_CODE_OAUTH_TOKEN` for
Claude Code, `OPENAI_API_KEY` and `CODEX_API_KEY` for a Codex API key. The
real value is never in an exec's environment, its command line, or a file
in the container. A request of the agent through the proxy to its
provider's host carries the real value.

The proxy answers an agent's placeholder with the credential of the
account the current turn runs on (`10`), so a turn sent by another member
uses that member's account. `09`'s reviewer, which runs `claude -p` in the task's container with the
owner's personal claude-code credential, gets the placeholder
`outpost:credential:REVIEWER_ANTHROPIC_API_KEY` or
`outpost:credential:REVIEWER_CLAUDE_CODE_OAUTH_TOKEN` in that variable
instead, with the proxy and CA variables; the proxy answers those two with
the owner's personal credential, so a task whose agent uses another
account keeps both apart.

### Provider secrets

A member's or team's secret named `GEMINI_API_KEY`, `GOOGLE_API_KEY`,
`OPENROUTER_API_KEY`, `GH_TOKEN`, `GITHUB_TOKEN` or `GITLAB_TOKEN` is given
to the same execs as today (`.agents/resume` and the agent, never the clone
or `.agents/setup`), as its placeholder. Its use is recorded in the audit
log as today. Secrets of any other name are given as their values, as
today. `ANTHROPIC_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`, `OPENAI_API_KEY` and
`CODEX_API_KEY` stay reserved for the agent's credential, as in `05`.

End-to-end flows:

- A member connects a Claude Code API-key account and creates a task. The
  task's start writes the CA files, the agent starts with the placeholder
  and the proxy settings, and a tool the agent runs (the repository's
  code) finds only the placeholder in its environment, while its request to
  `api.anthropic.com` through the proxy reaches the upstream with the
  member's real key.
- A member's secret `GH_TOKEN` is set; the agent's request to
  `api.github.com` carries the real token, and the same placeholder sent to
  `api.anthropic.com` is refused `403`.
- A member's Codex ChatGPT login has an access token about to expire;
  the task's start refreshes it on the server, the container's `auth.json`
  holds no real token, and the agent's request to `chatgpt.com` carries the
  rotated access token.

Constraint: the proxy must work for containers on Podman on Linux and on
`podman machine` on macOS, reached at the address `09` gives them.

## Design Decisions

1. Outpost runs its own proxy in the server instead of adopting OpenShell
   sandboxes: OpenShell's proxy exists only inside its sandboxes, whose SDK
   cannot yet stop and start a sandbox (`07` needs it). The user chose
   this.
2. The proxy intercepts TLS for bound hosts with an Outpost CA the
   container trusts, rather than rewriting each client's base URL: it
   covers every client that honours `HTTPS_PROXY` and the CA variables,
   `gh` and `git` included. The user chose this.
3. Secrets become placeholders by their name, from a fixed table, with no
   change to the secrets API. The user chose this.
4. Codex's ChatGPT login is in this package, not a later one. The user
   chose this.
5. Hosts no credential is bound to pass through untouched; default-deny
   egress is a later package. The user chose this.
6. The interception is built into `09`'s egress proxy rather than a second
   proxy: one `HTTPS_PROXY` per exec, one per-task proxy secret, and `09`'s
   host check runs before any interception, so `auto` keeps reviewing
   hosts.
7. Placeholders name their variable (`outpost:credential:<NAME>`), as
   OpenShell's do; the task is known from `09`'s proxy credentials, so a
   placeholder needs no randomness of its own.
8. The CA certificate is written into the container's home directory and
   named by variables, not installed into the image's trust store, so it
   needs no root and works on any image.
9. The synthesized id token copies the email and the
   `https://api.openai.com/auth` claim because Codex reads the plan and
   account from it; neither authenticates a request.
10. A refresh failure forwards the old token rather than refusing the
    request, so the member sees the provider's own `401` and the notice
    says what to do.
11. `.agents/resume` gets the proxy and CA variables because it gets the
    provider secrets' placeholders, which work only through the proxy; in
    `auto` its requests are checked by `09` like the agent's.
    `.agents/setup` gets neither, as it gets no secret.
12. The container's `auth.json` is made by `internal/accounts` after any
    refresh and handed to the Codex driver as the session's credential,
    which the driver writes as it does today.

## Dependencies

- `03_agent_accounts_secrets_and_audit` (active, implemented): the
  accounts and their sealed credentials, the secrets and their audit
  entries.
- `05_task_sessions` (active, implemented): the session's execs, scripts
  and agent drivers, whose decision 5 this package replaces for the
  credentials it names, and its REQ-2.2 and REQ-1.6, whose values become
  placeholders.
- `06_event_stream_and_mcp` (active): the session URL whose host `09`'s
  proxy variables name.
- `07_sleep_wake_and_waiting` (active): its services and terminal, which
  get the proxy and CA variables, and its servertest clock.
- `09_permission_modes` (active): the egress proxy, its per-task proxy
  secret and its proxy variables, which this package extends to intercept
  bound hosts and gives to resume and Codex sessions too.
- `10_sharing_driving_and_take_over` (active): the account of each turn, from which the
  proxy answers the agent's placeholders, and `SetCredential`.
- OpenShell (`agent-fox-dev/OpenShell`), as the design it follows.

## Verified External API

- Go standard library: `crypto/x509.CreateCertificate`,
  `crypto/ecdsa.GenerateKey`, `crypto/tls.Server` with
  `tls.Config.GetCertificate`, `crypto/tls.Dial`, `net/http.Hijacker`,
  `net/http.ReadRequest`.
- OpenShell `examples/codex-app-server/start-codex-app-server` (read in the
  local clone): the `auth.json` of `auth_mode` `chatgptAuthTokens` with an
  empty refresh token and an `alg` `none` id token, and `codex.yaml`: the
  refresh at `https://auth.openai.com/oauth/token` with client id
  `app_EMoamEEZ73f0CkXaXp7hrann`, the hosts `api.openai.com`,
  `chatgpt.com`. **unverified** against Codex itself.
- OpenShell `crates/openshell-driver-mxc/src/driver.rs` (read): the CA
  variables `NODE_EXTRA_CA_CERTS` (the CA alone) and `SSL_CERT_FILE`,
  `REQUESTS_CA_BUNDLE`, `CURL_CA_BUNDLE`, `GIT_SSL_CAINFO` (system bundle and
  CA).
- Claude Code honouring `HTTPS_PROXY` and `NODE_EXTRA_CA_CERTS`, Codex
  honouring `HTTPS_PROXY` and `SSL_CERT_FILE`: **unverified**, not read in
  this run.

## Glossary

- **placeholder**: the value `outpost:credential:<NAME>` a container
  receives in place of a credential.
- **bound host**: a host a credential may be sent to, from the table in
  *Which credentials*.
- **proxy secret**: `09`'s per-task secret in the proxy URL that tells
  the egress proxy which task a connection belongs to.

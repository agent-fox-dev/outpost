# Installation

How to run an Outpost server, what it needs from the host, what happens on the
first start, and what to keep safe. Every flag and file named here is listed in
[Configuration](configuration.md).

- [Requirements](#requirements)
- [Build and run](#build-and-run)
- [Run with podman compose](#run-with-podman-compose)
- [The first start](#the-first-start)
- [Sign-in providers](#sign-in-providers)
- [Health and readiness](#health-and-readiness)
- [Backups and upgrades](#backups-and-upgrades)

## Requirements

- **Linux or macOS.** Windows is not supported.
- **Go 1.27** to build the binary.
- **Podman**, reached through its libpod REST API socket. Every task, item
  session and health check runs in a Podman container. Each task container
  runs in a user namespace of its own (`userns auto`), so the engine must be
  able to give one. A rootful Podman, such as a Podman machine, needs a
  subordinate id range for the user `containers` in `/etc/subuid` and
  `/etc/subgid`, for example `containers:2147483647:2147483648`, and that user
  must exist.
- **git** on the server's host, for plain Git hubs.
- **Workspace images.** Each workspace names the image its sessions run in. It
  must hold `git` and `sh` and the agent's command line (`claude` for Claude
  Code, `codex` for Codex). For work items it must also hold `speca` (version
  1.6.3 or later, below 2.0) and the `af-spec` and `af-impl` skills.
- **An OAuth provider** (GitHub, Google or any OpenID Connect provider) for
  people to sign in.

## Build and run

```sh
go build -o outpost ./cmd/outpost
outpost serve --admin-email you@example.com --team-name acme
```

Without a configuration file the server listens on port 8080 on every
interface and keeps its database in `./data/apikit.db`. It serves plain HTTP;
put TLS in front of it with a reverse proxy.

The server reaches Podman at `unix:///run/podman/podman.sock` unless
`--engine-socket`, `OUTPOST_ENGINE_SOCKET` or `CONTAINER_HOST` names another
socket. When the engine does not answer within 5 seconds at start, the server
logs `container engine unreachable: <reason>` and serves anyway; only the
calls that need the engine answer 503 until it is back.

Task sessions reach the server for MCP at
`http://host.containers.internal:<port>` by default; set `--session-url` when
containers reach it at another address. Task containers join the container
network `outpost` (created when missing), on which the server reaches their
services for previews.

## Run with podman compose

```sh
OUTPOST_ADMIN_EMAIL=you@example.com podman compose up -d --build
podman compose logs outpost      # holds the bootstrap admin token, once
```

`compose.yaml` builds the image from `Containerfile` and runs `outpost serve`
with:

- its configuration in `/data/config` (with `secret.key`) and its database in
  `/data/data`, on the named volume `outpost-data`;
- port 8080 published;
- the host's Podman socket mounted at `/run/podman/podman.sock`: the rootful
  socket by default, or the one `OUTPOST_PODMAN_SOCKET` names, such as
  `$XDG_RUNTIME_DIR/podman/podman.sock` for rootless Podman;
- the network `outpost`, which task containers join too.

Holding the Podman socket is root on that engine whatever the uid, so the
service runs as uid 0 (rootless Podman maps it to the invoking user) with
`label=disable`. The image itself runs as the non-root user `outpost`.

`podman compose restart`, and `podman compose down` followed by `up`, keep the
team and its data. Only `podman compose down -v` removes them. `podman compose`
runs [podman-compose](https://github.com/containers/podman-compose).

## The first start

The first start creates the team and two things you must keep:

- **The bootstrap admin token** (`ak_admin_…`), printed once, alone on one
  line of standard output. It is never shown again. It can call apikit's admin
  routes (users and organizations) but has no personal accounts or secrets.
- **The secret key**, `secret.key`, 32 random bytes beside `config.toml`,
  readable by its owner only (mode 0600). Every agent credential, secret
  value, webhook signing secret and the egress proxy's CA key is stored
  encrypted with it (AES-256-GCM). The server never rewrites an existing key.

`--admin-email` (or `OUTPOST_ADMIN_EMAIL`) is required on the first start; the
first person who signs in with that email, in any letter case, joins the team
as its first Admin. `--team-name` names the team (default `team`) and is
ignored on later starts. Later starts serve the same team and print no token.

A start exits with code 1, before anything listens, when:

- it is the first start and no admin email is given;
- the database holds encrypted values but the key file is missing
  (`secret key missing: <path>`);
- the key file is not 32 bytes (`secret key <path> is not 32 bytes`);
- the configuration is invalid.

## Sign-in providers

People sign in through the providers of `config.toml`'s `[[oauth.providers]]`
entries: `github`, `google`, or any OpenID Connect provider with
`type = "oidc"`. Set `[server] external_url` to the address people reach the
server at: sign-in redirects and invite links are built from it.

```toml
[server]
external_url = "https://outpost.example.com"

[[oauth.providers]]
name = "github"
client_id = "${GITHUB_CLIENT_ID}"
client_secret = "${GITHUB_CLIENT_SECRET}"
```

The web UI's callback is `<external_url>/ui/callback`; register it with the
provider. [Configuration](configuration.md#configtoml) lists every key.

## Health and readiness

- `GET /healthz` answers while the server runs.
- `GET /readyz` answers once its database answers.
- `GET /api/v1/openapi.yaml` serves the API's OpenAPI 3.1 document without a
  credential.

## Backups and upgrades

Back up the database and `secret.key` together. The database without the key
holds encrypted values nobody can read; the key without the database is
useless. With compose both live on the volume `outpost-data`.

Task volumes (`outpost-task-<n>`) and item volumes (`outpost-item-<n>`) live in
Podman. The server deletes the volume of a task archived more than 30 days ago,
and of an item done or abandoned more than 30 days ago; the task, the item and
their transcripts stay readable. Audit entries are kept 365 days and events 7
days.

An upgrade is a new binary or image on the same database and key. A task that
was in a turn when the server stopped becomes `idle` with the notice `the
server restarted during this turn`; its next message resumes the conversation.

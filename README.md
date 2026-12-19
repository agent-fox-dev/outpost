# Outpost

Outpost is a server a team runs for its coding-agent work, and the `outpost`
command line that talks to it. This first part starts the server, creates the
team and admits its people: sign-in through an OAuth provider, invites, roles
and personal access tokens. It is built on
[apikit](https://github.com/txsvc/apikit), which supplies users, API keys,
tokens and organizations; the team is one apikit organization.

## Start a server

```sh
go build -o outpost ./cmd/outpost
outpost serve --admin-email you@example.com --team-name acme
```

| Flag | Environment | Meaning |
|---|---|---|
| `--admin-email` | `OUTPOST_ADMIN_EMAIL` | The bootstrap admin email. Required on the first start. |
| `--team-name` | `OUTPOST_TEAM_NAME` | The team's name, used on the first start only (default `team`). |

An empty flag or variable counts as unset.

On the first start the server creates the team and prints the **bootstrap
admin token** (`ak_admin_…`) once, alone on one line of stdout. Keep it: it
is never shown again. Later starts serve the same team, print no token and
ignore `--team-name`. A first start without an admin email exits with code 1
and a message naming `--admin-email`. Any failure before the server listens
is printed alone on stderr with exit code 1, including apikit's own
configuration errors.

Configuration is apikit's `config.toml`: `$XDG_CONFIG_HOME/config.toml` when
`XDG_CONFIG_HOME` is set, else `./config.toml`; without the file, the server
listens on port 8080 on every interface. The database is
`$XDG_DATA_HOME/apikit.db`, else `./data/apikit.db`. The API is always served
under `/api/v1`, whatever `mount_point` says. Sign-in providers are
`[[oauth.providers]]` entries (`github`, `google`, or `type = "oidc"`).

`GET /healthz` answers while the server runs, `GET /readyz` once its database
answers, and `GET /api/v1/openapi.yaml` serves the API's OpenAPI 3.1 document
without a credential.

### With podman compose

```sh
OUTPOST_ADMIN_EMAIL=you@example.com podman compose up -d --build
podman compose logs outpost      # holds the bootstrap admin token, once
```

The image runs `outpost serve` as a non-root user with its configuration in
`/data/config` and its database in `/data/data`, on the named volume
`outpost-data`, and publishes port 8080. `podman compose restart`, and
`podman compose down` followed by `up`, keep the team and the token; only
`podman compose down -v` removes them. `podman compose` runs
[podman-compose](https://github.com/containers/podman-compose); the image is
built from `Containerfile`.

## The team

- **Sign-in.** `POST /api/v1/auth/callback` with `{provider, code,
  redirect_uri}` returns the user and a new API key. A provider the
  configuration does not name answers 404 `unknown provider: <name>`. The
  first person who signs in with the bootstrap admin email (any letter case)
  joins the team as an Admin; a user the admin token creates with
  `POST /api/v1/users` does not.
- **Members.** Team endpoints answer 403 `not a member of the team` to a
  signed-in user who has not joined. `GET /api/v1/team` lists the team's
  name and its members, in the order they joined, each `admin` or `member`.
- **Invites.** An Admin creates an invite (`POST /api/v1/team/invites`,
  role `member` or `admin`, `expires_days` 1–30, default 7). Its 64-hex token
  and link `<external_url>/join/<token>` are shown once; only the token's
  SHA-256 is stored. A signed-in non-member joins with
  `POST /api/v1/invites/{token}/accept`. An invite can be used once; a
  revoked, used or expired one answers 410, and the admin token cannot join.
  The request log names the accept route, never the token.
- **Roles and removal.** An Admin changes a role with
  `PATCH /api/v1/team/members/{id}` and removes a member with `DELETE`,
  which also revokes every API key and token that member held. The team's
  last Admin can be neither demoted nor removed: 409
  `cannot remove the last admin`.
- **apikit's admin routes** (`/users…`, and `/orgs…` except reading an
  organization and its members) answer only to the bootstrap admin token;
  any other credential gets 403 `only the admin token may call this
  endpoint`.
- **Scopes.** Personal access tokens can carry Outpost's scopes besides
  apikit's: `tasks:read`, `tasks:drive`, `items:read`, `items:write`,
  `decisions:answer`, `workspaces:admin`, `team:admin` and `team:read`.
  `GET /api/v1/team` needs `team:read` of a token; the invite and member
  management endpoints need `team:admin`.

## The command line

The CLI is apikit's, with Outpost's commands added. Give it the server and a
credential with `--endpoint-url` and `--api-key` (or `AK_ENDPOINT_URL` and
`AK_API_KEY`, or its configuration in `$AK_CONFIG_DIR`, default `~/.ak`).

```sh
outpost team show
outpost team invites create [--role member|admin] [--expires-days N]
outpost team invites list
outpost team invites revoke <id>
outpost invites accept <token>
outpost team members set-role <id> admin|member
outpost team members remove <id>
```

apikit's `login`, `user`, `keys` and `tokens` commands are there too. Each
command prints a plain-text summary, or with `--json` the answer's body
(nothing for an answer without one). It exits 0 on success, 1 when the API
answers an error (printing the API's error envelope), and 2 when the server
cannot be reached or the command is wrong.

## Tests

```sh
go test ./... -count=1
go vet ./...
go test -tags podman ./test/compose/... -count=1   # needs Podman and podman-compose
```

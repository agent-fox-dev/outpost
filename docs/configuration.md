# Configuration

The server is configured by `outpost serve`'s flags (each with an environment
variable) and by apikit's `config.toml`. The command line has settings of its
own. A workspace's settings (models, allowed hosts, health command, image) are
not configuration; they are changed through the API, see
[Workspaces](workspaces.md#settings).

- [Server flags and environment variables](#server-flags-and-environment-variables)
- [config.toml](#configtoml)
- [Files the server keeps](#files-the-server-keeps)
- [Command line settings](#command-line-settings)

## Server flags and environment variables

A flag wins over its variable. An empty flag or variable counts as unset.

| Flag | Environment | Default | Meaning |
|---|---|---|---|
| `--admin-email` | `OUTPOST_ADMIN_EMAIL` | none | The bootstrap admin's email. Required on the first start. |
| `--team-name` | `OUTPOST_TEAM_NAME` | `team` | The team's name, read on the first start only. |
| `--engine-socket` | `OUTPOST_ENGINE_SOCKET`, else `CONTAINER_HOST` | `unix:///run/podman/podman.sock` | Podman's API socket, `unix:///path` or `tcp://host:port`. |
| `--task-cpus` | `OUTPOST_TASK_CPUS` | `2` | CPUs of each task's container. |
| `--task-memory-mb` | `OUTPOST_TASK_MEMORY_MB` | `4096` | Memory of each task's container, in MiB. |
| `--max-awake` | `OUTPOST_MAX_AWAKE` | `40` | How many tasks may have a running container at once; more wait `queued`. |
| `--spawns-per-day` | `OUTPOST_SPAWNS_PER_DAY` | `50` | How many children the team's tasks may spawn in a UTC day. `0` means the default; a negative value is refused. |
| `--session-url` | `OUTPOST_SESSION_URL` | `http://host.containers.internal:<port>` | The URL task sessions reach the server at, for MCP. |
| `--task-network` | `OUTPOST_TASK_NETWORK` | `outpost` | The container network every task container joins, created when missing. The server reaches the tasks' services on it. |
| `--notify-command` | `OUTPOST_NOTIFY_COMMAND` | none | A command run with `sh -c` for each workspace turning red or held and each decision; the event is one JSON line on its standard input. See [Notifications](requests-and-notifications.md#the-notify-command). |
| `--egress-addr` | `OUTPOST_EGRESS_ADDR` | `:3128` | The address of the egress proxy the sessions reach the network through. An address that cannot be bound is logged (`egress proxy: <error>; auto sessions get no network`) and the server starts without it. |
| `--proxy-gitlab-host` | `OUTPOST_PROXY_GITLAB_HOSTS` (comma-separated) | none | A self-managed GitLab host the egress proxy gives `GITLAB_TOKEN` to, besides `gitlab.com`. The flag repeats. |

## config.toml

The server reads apikit's configuration file: `$XDG_CONFIG_HOME/config.toml`
when `XDG_CONFIG_HOME` is set, else `./config.toml`. Without the file every
default applies. `$VAR` and `${VAR}` in the file are expanded from the
environment before it is parsed, which keeps secrets out of it.

| Section | Key | Default | Meaning |
|---|---|---|---|
| `[server]` | `port` | `8080` | TCP port. |
| | `bind` | `0.0.0.0` | Address to bind. |
| | `external_url` | empty | The address people reach the server at. Sign-in redirects, invite links (`<external_url>/join/<token>`) and the web UI's callback are built from it. |
| | `mount_point` | `/api/v1` | Ignored: Outpost always serves its API under `/api/v1`. |
| | `max_body_size` | `1MB` | Largest request body of an API route. |
| `[database]` | `path` | `$XDG_DATA_HOME/apikit.db`, else `./data/apikit.db` | The SQLite database. |
| `[logging]` | `level` | `info` | `panic`, `fatal`, `error`, `warn`, `info`, `debug` or `trace`. |
| | `log_health_probes` | `false` | Log `/healthz` and `/readyz` requests at debug level. |
| `[[oauth.providers]]` | `name`, `type`, `client_id`, `client_secret`, `issuer`, `authorize_url`, `token_url`, `userinfo_url`, `require_verified_email` | none | One sign-in provider per entry: `name = "github"` or `name = "google"` without `type`, or `type = "oidc"` with a name of your choice and an `issuer`. |

```toml
[server]
external_url = "https://outpost.example.com"

[database]
path = "/var/lib/outpost/apikit.db"

[[oauth.providers]]
type = "oidc"
name = "sso"
issuer = "https://sso.example.com/realms/team"
client_id = "outpost"
client_secret = "${SSO_CLIENT_SECRET}"
```

apikit's [configuration reference](https://github.com/txsvc/apikit/blob/v0.6.0/docs/configuration.md)
documents each key in full.

## Files the server keeps

| File | Where | Holds |
|---|---|---|
| `config.toml` | `$XDG_CONFIG_HOME`, else the working directory | The configuration above. Read only. |
| `secret.key` | Beside `config.toml` | 32 random bytes, mode 0600, made on the first start. Every stored credential and secret is encrypted with it. |
| `apikit.db` | `[database] path` | The team, users, keys, tasks, items, transcripts, events and the audit log. |

The image of `Containerfile` sets `XDG_CONFIG_HOME=/data/config` and
`XDG_DATA_HOME=/data/data`. Keep `secret.key` with the database: see
[Backups](installation.md#backups-and-upgrades).

## Command line settings

The command line finds its server and credential, in this order:

1. the flags `--endpoint-url` and `--api-key`;
2. the variables `AK_ENDPOINT_URL` and `AK_API_KEY`;
3. its configuration in `$AK_CONFIG_DIR`, default `~/.ak`, which `outpost
   login` writes.

`--ca-file` or `AK_CA_FILE` names a PEM file of CA certificates to trust besides
the system's, for a server behind a private certificate authority.
[The CLI reference](cli.md#server-and-credentials) gives the full order,
fallback variables included, and every command.

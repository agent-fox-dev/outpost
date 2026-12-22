# Outpost

Outpost is a server a team runs for its coding-agent work. Members hand work
to Claude Code or Codex, each agent runs in a container of its own on a
branch of the team's repository, and the work comes back through the same
checks and the same people as any other change. The `outpost` binary is both
the server and the command line that talks to it; the server also serves a
web UI.

## The problem

A coding agent on a laptop is one person's tool. It runs with that person's
credentials, on their machine, with whatever access they have, and its work
reaches the team only when they copy it over. Once a team runs agents at
scale, questions follow that a laptop cannot answer: whose account pays for
a run, which secrets an agent may see, what it may push or reach on the
network, who reviews its change before it lands, and how a colleague picks up
a session someone else started.

## How Outpost solves it

- **Workspaces.** An Admin registers each repository once, on its hub
  (GitHub, GitLab, Parley or plain Git), with a container image and a health
  command. Outpost checks it in a container before accepting it and shows
  what the hub's branch protection guarantees.
- **Tasks.** A task is one agent session on its own branch, `outpost/<n>`,
  in its own container. It runs on the member's agent account and secrets,
  keeps a transcript of everything it did, sleeps when idle and wakes on the
  next message. Members share tasks, drive them, take them over and hand them
  on.
- **Guardrails.** Credentials never enter the container: the agent sees
  placeholders, which an egress proxy swaps for the real value at the bound
  host only. In `auto` mode, the default for Claude Code, every push, every
  request to a host the task may not reach and every write outside the
  repository is held for a reviewer model, then for the owner.
- **Work items.** For changes the team wants landed, a work item goes from a
  description to a planned spec package, an implementation, a gate run, a
  review, a landing on the default branch, a health check and a push to
  origin. People decide at the points that are theirs: approving the plan,
  approving protected paths, settling a disagreement with the reviewer.
- **People in the loop.** Agents ask questions through requests, Outpost asks
  for decisions, and both arrive in each member's inbox, as notifications in
  the browser, by webhook and in a daily brief.

## Example

```sh
# Start the server. It needs Podman. The first start prints the bootstrap
# admin token once; whoever signs in with the admin email becomes an Admin.
outpost serve --admin-email you@example.com --team-name acme

# Sign in through an OAuth provider configured in config.toml.
outpost login --endpoint-url http://localhost:8080

# Register a repository as a workspace. The hub token comes on stdin.
echo "$GITHUB_TOKEN" | outpost workspaces register app --hub github \
  --repo acme/app --default-branch main --health 'make test' \
  --image ghcr.io/acme/app-dev:latest

# Connect an agent account and hand the agent a task.
outpost accounts add --agent claude-code --kind api_key --name work < key.txt
outpost tasks create --workspace app --agent claude-code --model sonnet \
  --prompt "Make the login test deterministic"

# Follow it, and answer what it asks.
outpost tasks transcript 1
outpost inbox
```

The same work is available at `http://localhost:8080/ui/`.

## Documentation

| Document | What it covers |
|---|---|
| [Installation](docs/installation.md) | Running the server with Podman or podman compose, first start, backups |
| [Configuration](docs/configuration.md) | Server flags, environment variables, `config.toml`, the CLI's settings |
| [Team and access](docs/team-and-access.md) | Sign-in, invites, roles, tokens, agent accounts, secrets, the audit log |
| [Workspaces](docs/workspaces.md) | Registering repositories, hubs, landing policy, protected paths |
| [Tasks](docs/tasks.md) | Agent sessions: messages, transcripts, sleep, previews, the terminal, sharing, hand-over |
| [Sandbox and credentials](docs/sandbox-and-credentials.md) | Permission modes, the guard, the egress proxy, credential placeholders |
| [Work items](docs/work-items.md) | Planning, implementation, gate, review, landing, verifying, publishing |
| [Requests, decisions and notifications](docs/requests-and-notifications.md) | The inbox, requests, decisions, notifications, webhooks |
| [Rules, the brief and issues](docs/rules-brief-and-issues.md) | Answers recorded as rules, the daily brief, stats, issue updates |
| [Events and MCP](docs/events-and-mcp.md) | The event stream and the MCP server agents use |
| [Web UI](docs/web-ui.md) | The browser UI under `/ui/` |
| [CLI reference](docs/cli.md) | Every `outpost` command |
| [API reference](docs/api.md) | Every route of the HTTP API |
| [Architecture](docs/architecture.md) | Components, packages, data flow, security model |
| [Development](docs/development.md) | Building, testing, the UI's toolchain, the spec workflow |
| [Decision records](docs/adr/README.md) | The decisions the code follows |

## Install

Outpost needs Go 1.27 to build and Podman to run task containers.

```sh
make build    # bin/outpost; make install puts it in $GOBIN
```

Or run it with podman compose, configuration and data on a volume:

```sh
OUTPOST_ADMIN_EMAIL=you@example.com podman compose up -d --build
podman compose logs outpost   # holds the bootstrap admin token, once
```

[Installation](docs/installation.md) covers the engine's requirements, sign-in
providers and what to back up.

## Develop

```sh
make          # list the targets
make check    # gofmt, lint, golangci-lint, test and build: run it before committing
make test     # Go tests, then the UI's checks
make ui       # rebuild the web UI into internal/web/dist
```

The browser tests need Chrome or Chromium; the Podman tests run under the
build tag `podman`. [Development](docs/development.md) has the details,
including how changes are specified and landed.

## License

Apache License 2.0; see [LICENSE](LICENSE).

# Steering

Directives for every agent and skill working on Outpost.

## Code

- Reuse before writing: the codebase, then apikit (users, keys, tokens,
  organizations, OAuth, the SQLite database, the base CLI), then the
  standard library. Add a dependency only when none of them does it.
- Linux and macOS are the platforms; Windows is not a target.
- Comments give the reason, not a citation: no spec or requirement ids in
  code; where a decision is the reason, cite the ADR.
- A rule the code follows that a spec did not state, or stated otherwise,
  goes into the feature's ADR in `docs/adr/`.

## Tests

- Organised by behaviour, not by spec: a test file is named for the code it
  tests, a test for what it checks. No per-spec, smoke, phase or property
  files, and no spec or test-case ids in names or comments. Variants of one
  behaviour are one table-driven test.
- Each behaviour is tested once, at the level where it lives: a handler
  through the router, a store or pure function directly. End-to-end tests
  (`cmd/outpost`, a built binary) only for what only that layer proves.
  Test code stays near the size of the code it tests.
- Use the shared helpers: `internal/servertest` (a server with members,
  workspaces and hubs), `internal/testutil` (fake GitHub, GitLab, Parley,
  OAuth, git repositories), and `agenttest`, `enginetest`, `eventstest`,
  `intercepttest`, `webtest` beside the code they fake. Tables come from
  `store.Migrate`, never from copied DDL.
- No tests of artefacts: not of an import graph, a build tag, a struct's
  fields or a document's content.
- Every test calls `t.Parallel()` unless it says why not. An expensive
  fixture (a migrated database, a repository) is built once and copied per
  test.
- The full suite stays under 120 seconds; a branch that pushes it over, or
  grows it by half, has a test-cost defect.
- Which test covers which criterion is written in the task's commit, not in
  the code.

## Documentation

A change updates the docs it makes wrong, in the same branch. Facts come from
the code, its help or `api/openapi.yaml`, never from a PRD.

| File | Holds | Update when |
|---|---|---|
| `README.md` | What Outpost is, the problem, how it solves it, an example, the docs map, install and develop in brief | The overview or setup changes |
| `docs/installation.md` | Requirements, Podman, compose, first start, sign-in, backups | Setup changes |
| `docs/configuration.md` | Server flags and variables, `config.toml`, files kept, CLI settings | A flag, variable or key changes |
| `docs/<feature>.md` | One guide per area: team-and-access, workspaces, tasks, sandbox-and-credentials, work-items, requests-and-notifications, rules-brief-and-issues, events-and-mcp, web-ui | The area's behaviour changes |
| `docs/cli.md` | Every command: usage, arguments, flags with defaults, output, an example | A command or flag changes |
| `docs/api.md` | How the API works, a table of every route, and each route's parameters, body, response and errors | A route changes; every operation of `api/openapi.yaml` is in it |
| `docs/architecture.md` | Components, packages, data flow, storage, security model | Any of those changes |
| `docs/development.md` | Building, make targets, tests, the UI toolchain | The build or tests change |
| `docs/adr/` | Decision records, indexed in `docs/adr/README.md` | A decision is made |
| `docs/generated/` | `go doc` of the public packages, written by `make doc` | An exported identifier or package comment changes |

Rules:

- The README holds no implementation detail: no packages, error messages,
  field lists or limits. Those go to `docs/`.
- A guide opens with what the feature is and why, then a quick start of real
  commands, then the reference. Internals a user needs go to
  `docs/architecture.md`, their reasons to an ADR.
- A document with more than four sections opens with a linked index.
- Short, concrete sentences; lists for enumerable things, prose for
  reasoning; no filler or marketing words; `->`, not unicode arrows. Never
  "TODO" or "TBD".
- Never edit `docs/generated/` by hand.

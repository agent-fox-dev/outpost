# Steering Directives

Project-level directives for every agent and skill working on this repository.
The shared directives come first; anything that is specific to this repository
lives in the **Repository Specifics** section at the end.

## Library Reuse

1. Before implementing any functionality, check whether it already exists in the codebase.
2. **Declared dependencies** — check the project's dependency manifest and existing imports before adding a new dependency.
3. **Standard library** — prefer the language's standard library over third-party alternatives.

## Target Platforms

The software MUST run on Linux or macOS systems.
Support for Windows or other operating systems is "best effort", but not a requirement.

## Documentation Freshness

After implementing any spec, you **must** update all affected documentation
before the session is considered complete. Outdated docs are treated as
regressions.

Before updating the documentation, run `make doc` first, to refresh the
generated API docs (see below).

**When to update:** Every time a spec implementation adds, changes, or removes
any of the items listed below, update the corresponding document in the same
session — not as a follow-up task.

| What changed | Update |
|---|---|
| REST endpoints or the public API added/changed/removed | `docs/api.md` |
| CLI commands, subcommands, or flags added/changed/removed | `docs/cli.md` |
| Config keys or env vars added/changed | `docs/configuration.md` |
| Architecture, package layout, or data flow changed | `docs/architecture.md` and/or relevant ADR |
| Setup, quickstart, or project overview changed | `README.md`, `docs/installation.md` |
| A feature's behaviour added/changed/removed | Its guide in `docs/` (see Repository Specifics) |

Do not write tests that check whether a doc or PRD exists or what it says.

Write the actual content, never "TODO" or "TBD". A doc listed above that does
not exist yet is created, not skipped; a repository without a REST API or CLI
keeps the file anyway and says in one line that it has none. Run `make check`
after the doc updates.

## Tests and Spec Traceability

Specs are the input to an implementation, not the shape of its tests or its
comments. Once a spec is implemented, the code, its tests and the ADRs are
the record; the spec is archived.

- **Tests are organised by behaviour, not by spec.** A test file is named for
  the area of the production code it tests (e.g. `create`, `sync`, `access`),
  and a test for the behaviour it checks (e.g.
  `Create rejects a duplicate slug`). Do not create per-spec test files,
  smoke, property, phase or group files, or test names and comments that
  carry spec or test-case ids (`TS_01_17`, `01-REQ-4.1`). The variants of one
  behaviour are one table-driven (parameterised) test.
- **Every behaviour is tested once**, at the level where it lives: a handler
  through the router, a store function directly, a pure function directly.
  Keep end-to-end tests (a real server, a built binary, real credentials) for
  what only that layer proves. The test code of a module stays near the size
  of its production code.
- **Use the shared helpers** (named under Repository Specifics) for fixtures,
  credentials, requests, responses and seeds; a module keeps one helpers file
  for what is specific to it. Create another module's tables with that
  module's schema function, never by copying its DDL.
- **Do not test artefacts**: no tests of an import graph, a build tag, the
  presence of a helper, a struct's fields, a documentation file's content, or
  that a module boundary holds.
- **Production comments give the reason, not a citation.** No spec or
  requirement ids in code comments; where a decision is the reason, cite the
  ADR.
- **Traceability lives with the work.** The map from a spec's test ids to the
  tests that cover them is written in the commit that implements the task,
  not in the code.

## Test Suite Cost

The full test suite runs before anything lands, so its cost is paid on every
package. Keep it proportional to the code, not to the history of the
repository.

- **Tests are independent and parallel-safe** unless they say why not: in Go
  `t.Parallel()`, in Python safe under `pytest-xdist`, in JavaScript no shared
  mutable state between files.
- **An expensive fixture is built once** per process (a migrated database, a
  repository, a key pair) and copied or cloned per test, not rebuilt.
- **The full suite stays within the gate budget**, 120 seconds unless this
  file's frontmatter sets `gate_budget_seconds`; a frontmatter holds a
  `version` and its `amendments` with it, or it is malformed (see
  `docs/configuration.md` of the spec tool). A full gate over
  the budget, or one that grew by more than half on a branch, is a test-cost
  finding: a minor defect that reaches someone.

## Generated Docs

`make doc` writes the API reference of every publicly accessible module of the
repository (no internal modules, no examples) to `docs/generated/`, one text
file per module, using the language's own doc tool. The files are committed to
git.

Their purpose is orientation: **when you start working on this repository, use
`docs/generated/` to find your way around.** It is the cheapest way to see which
modules exist, what each one is for and which types, functions and constants
it exports, before reading any source. Prefer it to scanning directories or
grepping for declarations.

- Never edit these files by hand; they are overwritten by `make doc`.
- Treat them as possibly stale: the code is authoritative. If a file disagrees
  with the source, regenerate it.
- Run `make doc` and commit the result whenever a change adds, removes or
  alters an exported identifier or a module's doc comment.

## Repository Specifics

### Documentation layout

| File | Holds |
|---|---|
| `README.md` | What Outpost is, the problem it solves, how, a short example, the map of the docs, install and develop in brief |
| `docs/installation.md` | Running the server: requirements, Podman, compose, the first start, sign-in providers, backups |
| `docs/configuration.md` | Server flags and environment variables, `config.toml`, the files the server keeps, the CLI's settings |
| `docs/team-and-access.md`, `docs/workspaces.md`, `docs/tasks.md`, `docs/sandbox-and-credentials.md`, `docs/work-items.md`, `docs/requests-and-notifications.md`, `docs/rules-brief-and-issues.md`, `docs/events-and-mcp.md`, `docs/web-ui.md` | One guide per feature area |
| `docs/cli.md` | Every command and subcommand of `outpost` |
| `docs/api.md` | Every route of the HTTP API |
| `docs/architecture.md` | Components, packages, data flow, storage, security model |
| `docs/development.md` | Building, testing, the UI's toolchain, how changes are made |
| `docs/adr/` | Decision records, with an index in `docs/adr/README.md` |

### Documentation rules

These apply to every document of the repository, new or changed.

1. **The README is the front door.** It says, in this order: what the
   repository is, the problem it solves, how it solves it, a short example of
   using it, where the further documentation is, how to install and how to
   develop. It holds no implementation detail: no internal packages, error
   messages, field lists or limits. Those go to `docs/`. A README of a
   subdirectory follows the same rule for its directory.
2. **Details live in `docs/`**, in the document of their area (the table
   above). A feature's guide opens with what the feature is and why it
   exists, then a quick start of real commands, then the reference.
3. **A document that lists many things opens with an index**: a linked table
   of contents right after its first paragraph, so a reader jumps to the
   section they need. `docs/cli.md` and `docs/api.md` always do; so does any
   guide with more than four sections.
4. **`docs/api.md`** explains how the API works (base URL, authentication and
   scopes, errors, pagination, the event stream) with examples, gives an
   overview table of every route (method, path, purpose, who may call it),
   and documents each route's parameters, request body, response and error
   codes. Every operation of `api/openapi.yaml` appears in it.
5. **`docs/cli.md`** documents every command and subcommand: usage,
   arguments, flags with defaults, what it prints, an example.
6. **Facts come from the code.** Every name, flag, default, field, status
   code and message is copied from the code, its help or the OpenAPI file,
   never from a PRD. Where the code differs from a spec, the docs say what
   the code does.
7. **Implementation detail a user needs** (container commands, encryption,
   package layout) goes to `docs/architecture.md`; the reasons behind it go
   to an ADR. Guides describe behaviour as a user or operator sees it.
8. **Style.** Short, concrete sentences; lists for enumerable things, prose
   for reasoning; no filler, no marketing words; `->`, not unicode arrows.

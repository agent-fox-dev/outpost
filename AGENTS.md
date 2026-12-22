# Agent instructions

Outpost is one Go binary (server, CLI and in-container guard) with a React UI
in `web/` whose build is committed. The rules for code, tests and docs are in
the steering file:

@.specs/steering.md

## Orient

1. `docs/architecture.md` for the packages and how data flows; the ADRs in
   `docs/adr/` for decisions the code alone does not show.
2. `git log --oneline -20` and `git status --short --branch`.

Read only files git tracks. The code is authoritative; open a reference doc
only to update it.

## Specs

Changes are specified before they are built: `af-prd` writes a PRD to
`.specs/prd/`, `af-spec` turns it into a package `.specs/NN_name/`, `af-impl`
implements it. `speca` reads and moves packages; never edit `progress.json` by
hand. Finished packages are sealed and moved to `.specs/archive/`, which is
history, not instructions. Signatures in a package's `external_apis` may be
unverified: check them against the installed library.

## Checks

- Between a package's tasks: its own gate, `speca <NN> --gate task`.
- Before every merge into `main`: `make check` on the merged tree (gofmt,
  vet, golangci-lint, the UI's lint and build check, every test, the build).
- After changing `web/`: `make ui` and commit `internal/web/dist`.

Containers mean Podman, never Docker. The test tags and their prerequisites
are in `docs/development.md`.

## Git

- Branch from `main` as `feature/<name>`; never commit to `main` directly.
- Conventional commits (`feat:`, `fix:`, `docs:`, `refactor:`, `test:`,
  `build:`, `chore:`), only the files of the change, no `Co-Authored-By` or
  other AI attribution.
- One coherent change per branch, no "while here" fixes; fix broken behaviour
  before adding new.
- Push the branch, merge it into `main` with `--no-ff`, push `main`, and end
  on `main` with a clean tree and a short note of what was done and what
  remains.

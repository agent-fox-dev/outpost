# Development

How to build Outpost, run its tests, work on the web UI and land a change.
[Architecture](architecture.md) describes the code's layout.

- [Building](#building)
- [Make targets](#make-targets)
- [Tests](#tests)
- [The web UI](#the-web-ui)
- [How changes are made](#how-changes-are-made)
- [Writing documentation](#writing-documentation)

## Building

```sh
make build                                  # bin/outpost
make install                                # into $GOBIN
podman build -t outpost -f Containerfile .
```

Go 1.27 builds the server and the CLI, without cgo: the database driver is
pure Go. The web UI's build is committed in `internal/web/dist` and embedded
in the binary, so building the Go code needs no Node.

`make build` and `make install` stamp the binary with the commit
(`git rev-parse --short HEAD`), the build time and, when `git describe
--tags` gives one, the version. `outpost version` prints the version and
commit; the server's `GET /version` adds the build time. Override them with
`make build VERSION=v1.2.0`.

## Make targets

`make` alone lists the targets.

| Target | Runs |
|---|---|
| `make build` | Builds `bin/outpost` |
| `make install` | Installs `outpost` with `go install` |
| `make check` | `make fmt`, `lint`, `golangci-lint`, `test` and `build`; run it before committing |
| `make test` | `go test ./... -count=1`, then the UI's vitest checks |
| `make coverage` | The Go tests with a coverage profile in `coverage.txt`, and its summary per function |
| `make fmt` | `gofmt -w` on every tracked Go file |
| `make vet` | `go vet -tags gitlab_live ./...` |
| `make lint` | `make vet`, the UI's `tsc`, `eslint` and `prettier --check`, then `make ui-check` |
| `make golangci-lint` | `golangci-lint run` with the rules of `.golangci.yml`, the `podman` and `gitlab_live` tests included; skipped with a note when golangci-lint is not installed |
| `make doc` | Writes `go doc -all` of the public packages (`api`, `cmd/outpost`) to `docs/generated/` |
| `make tidy` | `go mod tidy` |
| `make clean` | Removes `bin/` and `coverage.txt` |
| `make ui` | Rebuilds the UI into `internal/web/dist` |
| `make ui-check` | Fails when `internal/web/dist` is not the build of `web/` as it stands; `DIST=<dir>` compares another directory |

`make test`, `make lint` and the UI targets install the UI's packages with
`npm ci` when `web/node_modules` is missing. Run `make doc` and commit
`docs/generated/` when a change alters an exported identifier or a package's
doc comment.

## Tests

```sh
go test ./... -count=1
go test -tags podman ./internal/engine/... ./internal/tasks/... ./test/compose/... -count=1
```

- **Fakes.** The task and item tests run a fake agent that writes Claude
  Code's and Codex's output (`internal/agent/agenttest`), and a fake `speca`,
  on an in-process engine. `internal/servertest` starts a test server with
  members, workspaces and hubs; `internal/testutil` holds fake GitHub, GitLab,
  Parley and OAuth servers.
- **Podman.** Tests under the tag `podman` run on Podman itself and need
  `CONTAINER_HOST` naming its socket and podman-compose for `test/compose`.
  The engine must give a container `userns auto`; see
  [Installation](installation.md#requirements).
- **Browsers.** The tests of `internal/web`, and `TestE2E_WebTask` and
  `TestE2E_WebDecision` in `cmd/outpost`, drive headless Chrome or Chromium
  and skip without one. `CHROME_PATH` names the browser where it is not found.
  The UI's own vitest files run as subtests of `TestVitest` and skip without
  Node or `web/node_modules`.
- **End to end.** `cmd/outpost`'s tests build the binary with the tag
  `e2e_local`, which adds a local engine that runs each container's command
  on the host (`OUTPOST_ENGINE=local`, with `OUTPOST_LOCAL_ENGINE_PATH` and
  `OUTPOST_LOCAL_VOLUME_ROOT`) and test-only timings (`OUTPOST_IDLE_SCALE`,
  `OUTPOST_SLEEP_CHECK_EVERY`, `OUTPOST_CHECKIN_TICK`, `OUTPOST_CI_POLL_EVERY`,
  `OUTPOST_ITEM_TICK`, `OUTPOST_ISSUE_TICK`). A release binary has none of
  them.
- **Live GitLab.** `internal/hub`'s tests under the tag `gitlab_live` compare
  the GitLab stand-in with a real project: `OUTPOST_GITLAB_TEST_PROJECT`,
  `OUTPOST_GITLAB_TEST_TOKEN` and optionally `OUTPOST_GITLAB_TEST_URL`.

The full suite should stay within the gate budget of 120 seconds; the steering
file says how tests are organised.

## The web UI

The source is `web/`: React, Tailwind and Radix on the team's
[design system](https://github.com/agent-fox-dev/webui-design-system).

```sh
npm --prefix web ci
npm --prefix web run lint     # tsc, eslint, prettier --check
npm --prefix web test         # vitest
make ui                       # build into internal/web/dist; commit the result
```

- The design system's files are copied unchanged from the commit
  `web/design-system.lock.json` names, with the patches it lists;
  `web/src/design-system.test.ts` checks both.
- `web/src/design-rules.test.ts` keeps application code to the design
  system: no colour literals, no arbitrary Tailwind values, no raw form
  elements, no style props, page CSS only from the theme's tokens.
- `web/src/api.test.ts` checks that every call goes through `api.ts` or the
  event stream, to an operation of `api/openapi.yaml`, with a literal method
  and path.
- After changing `web/`, run `make ui` and commit `internal/web/dist`;
  `make ui-check` fails otherwise.

## How changes are made

Changes are specified before they are built. `AGENTS.md` is the entry point
for agents and people alike:

- `.specs/NN_name/` holds a spec package: `prd.md`, `requirements.json`,
  `tasks.json` and `progress.json`, which `speca` writes. PRDs live in
  `.specs/prd/`.
- Each task is implemented test-first on a branch `feature/<NN>-<name>` and
  gated by the package's own test commands (`make lint`, `make test`).
- Decisions the code follows where the spec said something else live in
  [`docs/adr/`](adr/README.md).
- Commits are conventional (`feat:`, `fix:`, `docs:` …); a branch is pushed,
  then merged into `main` with `--no-ff`.

## Writing documentation

`.specs/steering.md` holds the rules every document follows and says which
document a change must update. In short: the README says what Outpost is, why
and how to start; details live in `docs/`; long references open with an index.

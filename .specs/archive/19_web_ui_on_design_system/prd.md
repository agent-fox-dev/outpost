---
spec_id: "19"
spec_name: "web_ui_on_design_system"
title: "Web UI on the design system"
status: "archived"
created_at: "2026-12-19T19:54:55Z"
intent_hash: "93ebfcee59afe9f0240f161f44694cb53a01ad34b9d3798a66bed1907f8bc23d"
contract_hash:
  requirements.json: "36e401361facea65a0783438196de4c97d2bc463a721512118029d12a535977e"
  tasks.json: "38f94300cf2c6efc845fbcbec22d0793c7a9e0bcedebcc30cdda47068290da0a"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
supersedes: ["18"]
---

# Web UI on the design system

This package supersedes `18` (web_ui_design_system), which superseded `16`
(web_ui): the same UI, built on the team's shared design system,
webui-design-system, which is mandatory, with the findings of an adversarial
review of `18` answered.

## Intent

People who would rather not live in a terminal can do in a desktop browser
what the CLI does: sign in, accept an invite, follow tasks and items as they
happen, answer what waits for them, read a diff and comment on its lines,
open previews and the terminal, and run the team's settings. The UI is a
client of the public REST API and event stream and nothing else, so it
can do no more than any other client. It looks and works like the team's
other web UIs, because it is built on their shared design system.

## Goals

- A single-page UI served by `outpost serve` under `/ui/`, built on
  webui-design-system (React, Tailwind CSS v4, shadcn/ui and GodUI
  components, its application frame), with no server code of its own
  beyond serving files.
- Every call the UI makes is an operation of the server's OpenAPI document,
  and its live views follow `GET /api/v1/events`, resuming with the last
  event id.
- Task and item views with the live transcript, the "needs you" list, the
  diff with line comments, previews, the terminal, and the workspace, team,
  audit and account settings.

## Non-goals

- A light or dark switch: the theme follows the system, as the design
  system does.
- The template's own server, Cloudflare deployment, Google sign-in and
  demo login.

- Mobile layouts and offline use.
- Any route the UI alone uses: what the UI cannot do through the API, it
  does not do.
- GitLab (`17`).

## Background

`02` signs people in through apikit's `GET /api/v1/auth/providers` and
`POST /api/v1/auth/callback` {provider, code, redirect_uri, expires}, whose
redirect URI must match the configured `external_url` (or loopback), and
which revokes the user's other API keys; and accepts invites with
`POST /api/v1/invites/{token}/accept`. `06` streams events as
`text/event-stream` with `Last-Event-ID`, answering `410` for an id older
than 7 days. `07` gives previews (`/p/<ticket>/`) and the terminal (a
WebSocket on a one-use URL with binary frames and a `resize` text frame).
`08` to `15` give the inbox, decisions, sharing, diff and comments, items,
landing, delegation, rules and the brief.

webui-design-system (github.com/agent-fox-dev/webui-design-system, MIT) is
a template to copy, not a package to depend on: its design system is
`theme.css`, `motion.css`, `styles.css`, the vendored components in
`components/ui/`, `AppShell`, `Icon`, `BarChart` and `useConfirm`, and its
framework a small router and `api()`. Light and dark follow the system.

## Requirements

### Serving and signing in

`outpost serve` serves the UI's files at `/ui/`; any other path under
`/ui/` without a file extension answers `index.html`, a missing file
answers `404`, `/` redirects to `/ui/` and an invite link `/join/<token>`
to `/ui/invite/<token>`. Every UI
answer carries a Content-Security-Policy allowing only the server's own
origin. The sign-in page lists the providers and sends the person to the
chosen one with the redirect URI `<external_url>/ui/callback` and a random
state; the callback page checks the state, exchanges the code for an API
key (expiring in 30 days) and keeps it in the browser's local storage until
the person signs out. `/ui/invite/<token>` accepts an invite after
sign-in.

The UI is built from the design system's files, copied unchanged at one
commit and recorded with their hashes. Every signed-in page sits in the
design system's frame with the tabs Tasks, Items, Needs you and Settings;
its controls are the design system's components, its colours its tokens.
An action that cannot be undone asks first through the design system's
confirmation dialog. The built UI is committed, so the Go build needs no
Node.

### Only the public API

Every request goes through one client function that sends the API key as a
bearer token to a path of the OpenAPI document. Live views read the event
stream with `fetch`, so the key travels in a header, reconnect with the
last event id they saw after a drop, and on `410` reload their data and
say so.

### Tasks and items

Lists of tasks (own and shared) and items, filtered as the API filters.
A task's view: its transcript live, messages sent, stop, notes, sharing for
its owner, take-over with the command to run. An item's view: its state,
thread, versions with their checks, lands and its decisions.

### Needs you

The member's inbox: requests and decisions oldest first, answered in place
(with `record` where it applies), mentions and done entries dismissed, and
"waiting on" what they asked others.

### Diff, previews and terminal

The diff of a task as files and hunks; a comment on a line sends
`POST /api/v1/tasks/{n}/comments` {path, line, text}. The task's
declared services open as previews, and the terminal opens in the page.

### Settings

Workspace settings for Admins (models, health command, health timeout,
image, protected paths,
allowed hosts, pause), team members and invites, the audit log with its
filters, and the member's own agent accounts, secrets and brief time.

End-to-end: a member signs in, opens a task, follows its transcript live,
sends a message and sees the agent's answer appear. And: a member answers a
plan decision in the needs-you list and sees the item move to `ready`.

## Design Decisions

1. The UI is a React and TypeScript application in `web/`, made from
   webui-design-system at commit `56ff781b194d452141641f6f25c73f8298d27331`: its design-system files are
   copied unchanged, a test holding them to upstream hashes the package
   itself gives. Vite builds it into `internal/web/dist`,
   which is committed and embedded with `go:embed`, so `go build`,
   `go install` and the Containerfile need no Node; Node 22 is needed to
   change or test the UI, and `make ui-check` fails when `dist` is stale.
   The terminal uses `@xterm/xterm` from npm.
2. The API key lives in `localStorage` and is sent as `Authorization:
   Bearer`; nothing in the UI uses cookies, so no CSRF surface appears.
   Signing in on the web revokes the member's other API keys, as apikit
   does for every sign-in; the CLI keeps working with a personal access
   token.
3. Every call goes through `api(method, path, body, query)` in
   `web/src/api.ts`; a vitest test parses the application's files with the
   TypeScript compiler API and checks each call's method and path against
   `api/openapi.yaml`. The design system's own files are held unchanged
   instead (decision 1).
4. Browser tests drive the UI with `chromedp` against a servertest server
   with the in-process engine and fakes; they skip when no Chrome or
   Chromium is installed.
5. The source PRD's limits (25 members, 40 awake containers, 10 viewers per
   transcript, 200 open items per workspace on an 8 CPU, 32 GB host) are
   capacity targets, not caps; this package enforces none of them.
6. The redirect URI is the page's own origin plus `/ui/callback`, so the
   server's `external_url` must be the address people open; apikit refuses
   any other.
7. Previews share the UI's origin, so their answers carry a `sandbox` CSP:
   a preview runs in an opaque origin and cannot read the stored API key.
   The UI's own CSP allows inline styles, which xterm.js and Radix need; scripts stay
   `'self'` only.
8. An item's open decisions in its view are the viewer's own, from
   `GET /me/inbox`: no route lists an item's decisions for everyone, and this
   package adds no route. The view re-reads versions, lands and the inbox on
   the item's `item.state` and notification events, since no event carries
   them.
9. The tasks list filters only by `shared`, the one filter `GET /tasks`
   takes; filters the API lacks are not faked in the page.
10. The page holds one event stream without `?task`, so an open browser tab
   does not keep a task awake under package 07's holds.
11. The package's test commands are `make test` and `make lint`, which run
   the Go checks and then the UI's (vitest, `tsc`, eslint, prettier and
   `make ui-check`), with `go vet -tags gitlab_live` as package 17's
   linter has it; `go.mod` ignores `web/node_modules`.
12. Only the template's design system and framework are taken: Outpost's
   server stays the backend, and the sign-in is apikit's, not the
   template's Google cookie session.
13. The application's own files may not use raw form elements, inline
   styles or colour literals, nor packages beyond the design system's and
   xterm's; a vitest test enforces it.
14. `AppShell.tsx` is the one design-system component whose code assumes
   the template's server: it reads `GET /me` and signs out by posting
   `/auth/signout`. It is patched in its account menu alone (Settings at
   `/ui/settings`, Sign out through `api.ts`'s `signOut`), and `api.ts`
   gives the `getMe` it imports, reading `GET /user`; the patches are
   given exactly by the package, kept beside the upstream originals, and a
   test proves that applying them to the originals gives the copies.
   `components.json` is patched in its one path, and `Icon.tsx` gains
   Outpost's mark and new icons the same way.
15. The design system has no checkbox or switch: `paused` is a Button that
   reads Pause or Resume, and a diff line is commented through a ghost
   Button on its number.
16. The terminal takes its colours from the theme at run time, through the
   computed colours of the theme's variables, since colour literals are
   banned from the application's files.

## Dependencies

- `02` sign-in and invites; `05` tasks; `06` the event stream; `07`
  previews and the terminal; `08` the inbox and decisions; `10` sharing,
  diff and comments; `11`–`13` items; `15` rules and the brief.

## Verified External API

- apikit v0.6.0 `GET /auth/providers` and `POST /auth/callback`: read in
  its `docs/api.md`.
- webui-design-system at `56ff781b194d452141641f6f25c73f8298d27331`: README, `AGENTS.md`,
  `docs/design-system.md`, `package.json`, `vite.config.ts`, `router.tsx`,
  `api.ts`, `App.tsx` and `SignIn.tsx`, read in this run.
- **unverified**: `github.com/chromedp/chromedp` (latest), `@xterm/xterm`
  5 and `@xterm/addon-fit`, the TypeScript compiler API, the `yaml`
  package, and the `ignore` directive of `go.mod`.

## Glossary

- **UI**: the browser client served under `/ui/`.

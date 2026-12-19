---
spec_id: "16"
spec_name: "web_ui"
title: "Web UI"
status: "superseded"
created_at: "2026-12-19T18:32:04Z"
intent_hash: "76c9e98bb70f97afd477fa069ab3b564737473904c301641f45733f3afaef21d"
contract_hash:
  requirements.json: "aa262852e735367ec70c807e79089260bb80be5b56c91acf17b5129054cab4a6"
  tasks.json: "8fa25cebffa05bcc5eb537806d20b0774348701a2f50b4161fd26da7865dfcc9"
schema_version: 3
source: ".specs/prd/01-run-share-and-land-coding-agent-work.md"
---
> **DEPRECATED:** This specification has been superseded by spec 18. Refer to the replacement specification for current requirements.


# Web UI

## Intent

People who would rather not live in a terminal can do in a desktop browser
what the CLI does: sign in, accept an invite, follow tasks and items as they
happen, answer what waits for them, read a diff and comment on its lines,
open previews and the terminal, and run the team's settings. The UI is a
client of the public REST API and event stream and nothing else, so it
can do no more than any other client.

## Goals

- A static single-page UI served by `outpost serve` under `/ui/`, with
  no build step and no server code of its own beyond serving files.
- Every call the UI makes is an operation of the server's OpenAPI document,
  and its live views follow `GET /api/v1/events`, resuming with the last
  event id.
- Task and item views with the live transcript, the "needs you" list, the
  diff with line comments, previews, the terminal, and the workspace, team,
  audit and account settings.

## Non-goals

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

1. Plain HTML, CSS and JavaScript modules embedded with `go:embed` in
   `internal/web`; no Node toolchain, no bundler. The terminal uses
   xterm.js, vendored with its licence.
2. The API key lives in `localStorage` and is sent as `Authorization:
   Bearer`; nothing in the UI uses cookies, so no CSRF surface appears.
   Signing in on the web revokes the member's other API keys, as apikit
   does for every sign-in; the CLI keeps working with a personal access
   token.
3. Every call goes through `api(method, path, body)` in `static/js/api.js`;
   a Go test scans the UI's modules for its call sites and checks each
   method and path against `api/openapi.yaml`.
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
   The UI's own CSP allows inline styles, which xterm.js needs; scripts stay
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

## Dependencies

- `02` sign-in and invites; `05` tasks; `06` the event stream; `07`
  previews and the terminal; `08` the inbox and decisions; `10` sharing,
  diff and comments; `11`–`13` items; `15` rules and the brief.

## Verified External API

- apikit v0.6.0 `GET /auth/providers` and `POST /auth/callback`: read in
  its `docs/api.md`.
- **unverified**: `github.com/chromedp/chromedp` (latest),
  `github.com/tdewolff/parse/v2/js` (the module scan's parser) and `@xterm/xterm` 5
  (its ES module build `xterm.mjs`).

## Glossary

- **UI**: the browser client served under `/ui/`.

# Web UI

The server serves a browser UI under `/ui/`: `/` redirects there, and an
invite's link `<external_url>/join/<token>` leads to `/ui/invite/<token>`. It
uses the same API as the command line, with the key it gets at sign-in.

- [Pages](#pages)
- [Live updates](#live-updates)
- [Security](#security)

## Pages

| Page | Path | What it does |
|---|---|---|
| Sign in | `/ui/signin` | Offers each configured provider. The callback, `/ui/callback`, trades the code for an API key valid 30 days, kept in the browser's `localStorage`. |
| Invite | `/ui/invite/<token>` | Accepts an invite, signing in first when needed. |
| Tasks | `/ui/tasks` | Your tasks, and under Shared those you have a role on. |
| Task | `/ui/tasks/<n>` | The transcript, live. Drivers send messages and notes, stop the task (after a confirmation) and take it over; the owner shares it. Previews opens each service with a port in a new tab. |
| Diff | `/ui/tasks/<n>/diff` | Files and hunks; a line's number opens a review comment on it. |
| Terminal | `/ui/tasks/<n>/terminal` | A shell in the task's container. |
| Items | `/ui/items` | Items, filtered by state, workspace and mine. |
| Item | `/ui/items/<n>` | State, thread, versions with their gate and review, land attempts, and your open decisions. |
| Needs you | `/ui/inbox` | Answers requests and decisions in place, with a comment and a record form where they apply; dismisses mentions and finished items; lists what your tasks wait on. |
| Settings | `/ui/settings` | Your agent accounts, secrets and brief time. Admins also change a workspace's settings a field at a time, the team's roles and invites, and read the audit log. |

A request answered 401 signs you out and brings you back to the same page
after you sign in again. Every action that cannot be undone asks for a
confirmation first.

## Live updates

Each page opens one event stream, `GET /api/v1/events`. After a drop it
reconnects at once with the last event id; after a refused attempt it waits 1,
2, 4 and then 5 seconds. When the server no longer holds the events since the
last one seen (410), every view reads its data again and the page says some
updates were missed.

## Security

- Every page and file of the UI is served with `Content-Security-Policy:
  default-src 'self'; connect-src 'self'; img-src 'self' data:; style-src
  'self' 'unsafe-inline'; script-src 'self'; frame-ancestors 'none'`.
- The API key travels only in the `Authorization` header, never in a URL.
- A preview, under `/p/<ticket>/`, is served with `Content-Security-Policy:
  sandbox allow-scripts allow-forms allow-popups`, whatever the service sends,
  so the previewed page has an opaque origin and cannot read the UI's key.

How the UI is built and checked is in [Development](development.md#the-web-ui).

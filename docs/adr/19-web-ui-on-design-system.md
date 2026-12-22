# The web UI on the design system: decisions the code follows

Package `19_web_ui_on_design_system`. Each entry is a rule the code follows
where the specification said something else or nothing, with where it lives.

## The design system and the build

- The design system's files are copied unchanged from commit `56ff781` of
  `agent-fox-dev/webui-design-system`. `AppShell.tsx`, `components.json` and
  `Icon.tsx` carry Outpost's patches, which `web/design-system.lock.json`
  lists as upstream and Outpost text; the originals are kept in
  `web/design-system/upstream/`. `TestDesignSystemUnchanged`
  (`web/src/design-system.test.ts`) applies the patches to the originals
  and compares.
- `@xterm/xterm` and `@xterm/addon-fit` are dependencies beside the
  design system's, bundled by Vite with xterm's CSS.
- `web/scripts/ui-check.mjs` builds into a temporary directory with
  `NODE_ENV` and the mode set to production, because vitest sets
  `NODE_ENV=test` and the build would differ from `make ui`'s.
- The vitest checks run under `go test` as the subtests of
  `internal/web/vitest_test.go:TestVitest`, one file at a time, so that
  `speca` records their evidence by a Go test name. They skip without
  Node or `web/node_modules`.

## Sign-in and the frame

- `servertest.WithOAuthProvider` registers a second provider as type
  `oidc`, because apikit takes the `github` type only under the name
  `github`. `testutil.FakeOAuth` answers the OIDC claims too.
- The redirect from `/ui/` to `/ui/tasks` is an effect of `App`, after
  its location listener, so that a page's own effect cannot run before
  the router hears the change. (`web/src/App.tsx`)
- The server's log names an invite's path as `/join/{token}` and
  `/ui/invite/{token}`, never the token. (`internal/server/signin.go`:
  `redactUIToken`)

## Live updates

- `web/src/stream.ts` reads the stream with `fetch` and the bearer key,
  since `EventSource` sends no header; a page subscribes with a filter
  of types (a trailing `*` matches a prefix), task and item. It opens
  with the first subscriber and closes with the last, reconnects at once
  after a drop and waits 1, 2, 4 and then 5 s after a failed attempt.
  Events are taken once by id.
- A stream that ends having sent nothing is a failed attempt, so a proxy
  that answers 200 and closes cannot make the page reconnect without a
  pause. A block with an id and no event it can read (the id a fresh
  stream opens with, or an event that does not parse) moves the resume
  point past it. The last id belongs to the key it was read with; another
  key starts afresh.
- A view's read keeps the transcript lines the stream brought while the
  read was on its way, as far as they follow on without a gap
  (`web/src/transcript.ts`: `merge`).
- A view re-reads on its events and after a 410, by a counter its read
  effect depends on, so that no effect sets state before its read
  answers. The item view re-reads on a notification whose `link` is
  `/items/<n>`, which is how a notification names an item.
- `servertest.DropStreams` and `RefuseStreams(n)` end every open stream
  and answer the next n stream requests 503, for the tests of a drop and
  a held-off stream.

## Pages

- The documented-operations check reads each API call's method and path
  as literals, so a page writes out every path (`/decisions/${id}/answer`
  and `/requests/${id}/answer`) rather than building it from a variable.
- The diff parser numbers added and unchanged lines as in the new file;
  a deleted line has no number and takes no comment. (`pages/Diff.tsx`:
  `parsePatch`)
- Previews: the tab is opened at the click, so no popup blocker refuses
  it, then pointed at the preview with no opener. Every answer under
  `/p/` carries `tasks.PreviewCSP`, set before the proxy, and a service's
  own `Content-Security-Policy` is dropped. (`internal/tasks/preview.go`)
- The terminal's colours are read from probe elements styled with the
  theme's variables and drawn on a canvas, then given to xterm as hex:
  the theme writes oklch, and the design rules allow no colour function
  in application code. `#terminal` is 60vh high (`web/src/app.css`), so a
  narrower window changes its columns alone.
- A path parameter that does not decode (`%C3%28`) matches no route, so
  the page reads Not found. (`web/src/App.tsx`: `match`)
- Settings: every field is saved by a request of its own, so a refusal
  belongs to one field; a member's role is a select that shows the
  choice at once and returns to the role on a refusal. The audit page's
  since and until are `datetime-local` inputs, sent as RFC 3339 in UTC;
  More asks once at a time, and drops a page asked for under a filter
  since changed.

## Tests

- The browser tests run one at a time, and `TestVitest`'s files in
  sequence: each starts Chrome or Node, and run together they slowed the
  other packages' timing tests enough to fail them.
- `webtest.Keys` types into a terminal with `Input.insertText` and one
  Enter key press, because chromedp's `SendKeys` sends a keyDown and a
  char per key and xterm reads both. `webtest.Front` brings a tab back in
  front: Chrome runs no animation frame, so xterm draws nothing, in a tab
  behind another.
- `TestDiff` stores the spec's example hunk (`@@ -40,5 +40,6 @@` opening
  on ` a`) as an archived task's snapshot, since git's three lines of
  context cannot produce it; `TestPreviewAndTerminal` serves on free ports
  rather than 8080 and 9090, which the local engine shares with the host.

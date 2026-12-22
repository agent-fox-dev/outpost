package tasks_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// preview is a preview as POST /tasks/{n}/previews answers it.
type preview struct {
	URL       string `json:"url"`
	Port      int    `json:"port"`
	ExpiresAt string `json:"expires_at"`
}

// openPreview asks for a preview of port of task n with the credential.
func (f *fixture) openPreview(t *testing.T, credential string, n int64, port int) *servertest.Response {
	t.Helper()
	return f.s.Do(t, http.MethodPost, taskPath(n, "previews"), credential, map[string]any{"port": port})
}

// previewOf opens a preview of port of task n with the member's key,
// failing the test on anything but 201.
func (f *fixture) previewOf(t *testing.T, n int64, port int) preview {
	t.Helper()
	r := f.openPreview(t, f.memberKey, n, port)
	if r.Status != http.StatusCreated {
		t.Fatalf("opening a preview of port %d: status %d: %s", port, r.Status, r.Body)
	}
	var p preview
	r.JSON(t, &p)
	return p
}

// setGrant gives the member the role on task n as its owner, or with ""
// takes their grant away.
func (f *fixture) setGrant(t *testing.T, n int64, userID, role string) {
	t.Helper()
	if role == "" {
		if r := f.s.Do(t, http.MethodDelete, taskPath(n, "grants/"+userID), f.memberKey, nil); r.Status != http.StatusNoContent {
			t.Fatalf("taking the grant away: status %d: %s", r.Status, r.Body)
		}
		return
	}
	if r := f.s.Do(t, http.MethodPut, taskPath(n, "grants/"+userID), f.memberKey, map[string]any{"role": role}); r.Status != http.StatusOK {
		t.Fatalf("granting %s: status %d: %s", role, r.Status, r.Body)
	}
}

// proxied is an answer under /p/.
type proxied struct {
	status int
	header http.Header
	body   string
}

// through sends a request without a credential to the path under the
// preview URL u.
func (f *fixture) through(t *testing.T, method, u, path, body string) proxied {
	t.Helper()
	var in io.Reader
	if body != "" {
		in = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, f.s.URL+strings.TrimSuffix(u, "/")+path, in)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 90 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s%s: %v", method, u, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return proxied{status: resp.StatusCode, header: resp.Header, body: string(b)}
}

// errorOf is the error message of an answer, "" when it holds none.
func (p proxied) errorOf() string {
	r := servertest.Response{Status: p.status, Header: p.header, Body: []byte(p.body)}
	return r.ErrorMessage()
}

// webTask creates a task of a workspace whose services.yaml declares web
// on a free port, waits for its first turn, and answers it and the port.
func (f *fixture) webTask(t *testing.T, ws string, extra string) (int64, int) {
	t.Helper()
	port := freePort(t)
	f.gitWorkspace(t, ws, map[string]string{servicesPath: "services:\n" + webService("web", port) + extra})
	n := f.create(t, f.memberKey, taskBody(ws, "hello", nil)).Number
	f.waitState(t, n, "idle")
	return n, port
}

func TestPreview_Open(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)
	n, port := f.webTask(t, "web", "")

	r := f.openPreview(t, f.memberKey, n, port)
	if r.Status != http.StatusCreated {
		t.Fatalf("opening a preview: status %d: %s", r.Status, r.Body)
	}
	var fields map[string]any
	r.JSON(t, &fields)
	if got := sortedKeys(fields); strings.Join(got, ",") != "expires_at,port,url" {
		t.Fatalf("a preview has the fields %v", got)
	}
	var p preview
	r.JSON(t, &p)
	ticket, ok := strings.CutPrefix(p.URL, "/p/")
	if !ok || !strings.HasSuffix(ticket, "/") || p.Port != port || !at(t, p.ExpiresAt).Equal(clock.Now().Add(8*time.Hour)) {
		t.Fatalf("the preview is %+v, want /p/<ticket>/ of port %d until %v", p, port, clock.Now().Add(8*time.Hour))
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSuffix(ticket, "/"))
	if err != nil || len(raw) < 16 {
		t.Fatalf("the ticket %q holds %d bytes (%v), want at least 16", ticket, len(raw), err)
	}

	otherID, otherKey := f.s.MakeMember(t, "other")
	if r := f.openPreview(t, otherKey, n, port); r.Status != http.StatusNotFound || r.ErrorMessage() != "task not found" {
		t.Fatalf("another member: status %d %q, want 404 task not found", r.Status, r.ErrorMessage())
	}

	// A Watcher's ticket is honoured while they hold the role.
	f.setGrant(t, n, otherID, "watcher")
	r = f.openPreview(t, otherKey, n, port)
	var watched preview
	r.JSON(t, &watched)
	if r.Status != http.StatusCreated {
		t.Fatalf("a Watcher opening a preview: status %d: %s", r.Status, r.Body)
	}
	if got := f.through(t, http.MethodGet, watched.URL, "/", ""); got.status != http.StatusOK {
		t.Fatalf("a Watcher's preview: status %d %q, want 200", got.status, got.errorOf())
	}
	if r := f.openPreview(t, f.memberKey, n, 9999); r.Status != http.StatusBadRequest || r.ErrorMessage() != "port 9999 is not a service of this task" {
		t.Fatalf("an undeclared port: status %d %q", r.Status, r.ErrorMessage())
	}

	// An asleep task answers from the services of its last start, without
	// waking.
	f.putToSleep(t, clock, n)
	asleep := f.previewOf(t, n, port)
	if r := f.openPreview(t, f.memberKey, n, 9999); r.Status != http.StatusBadRequest {
		t.Fatalf("an undeclared port of an asleep task: status %d", r.Status)
	}
	time.Sleep(300 * time.Millisecond)
	f.wantState(t, n, "asleep", "after a preview was opened")

	// A Watcher's preview does not wake the task; without the role the
	// ticket is not honoured.
	if got := f.through(t, http.MethodGet, watched.URL, "/", ""); got.status != http.StatusBadGateway || got.errorOf() != "preview unreachable: task is not awake" {
		t.Fatalf("a Watcher's preview of an asleep task: status %d %q, want 502 preview unreachable: task is not awake", got.status, got.errorOf())
	}
	f.wantState(t, n, "asleep", "after a Watcher's preview")
	f.setGrant(t, n, otherID, "")
	if got := f.through(t, http.MethodGet, watched.URL, "/", ""); got.status != http.StatusNotFound || got.errorOf() != "preview not found" {
		t.Fatalf("a former Watcher's preview: status %d %q, want 404 preview not found", got.status, got.errorOf())
	}

	// A ticket is honoured only while its user may still open the task.
	if r := f.s.Do(t, http.MethodDelete, "/api/v1/team/members/"+f.memberID, f.adminKey, nil); r.Status != http.StatusNoContent {
		t.Fatalf("removing the member: status %d: %s", r.Status, r.Body)
	}
	for _, u := range []string{p.URL, asleep.URL} {
		if got := f.through(t, http.MethodGet, u, "/", ""); got.status != http.StatusNotFound || got.errorOf() != "preview not found" {
			t.Fatalf("a removed member's preview: status %d %q, want 404 preview not found", got.status, got.errorOf())
		}
	}
	f.wantState(t, n, "asleep", "after a removed member's preview")
}

// sandboxed fails the test unless the answer carries the one
// Content-Security-Policy that runs a preview in an opaque origin, away
// from the web UI's storage.
func sandboxed(t *testing.T, p proxied) {
	t.Helper()
	if got := p.header.Values("Content-Security-Policy"); !slices.Equal(got, []string{"sandbox allow-scripts allow-forms allow-popups"}) {
		t.Fatalf("the preview's answer %d carries Content-Security-Policy %q", p.status, got)
	}
}

func TestPreview_Proxy(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)

	t.Run("not listening", func(t *testing.T) {
		t.Parallel()
		// The wait is shortened to keep the test fast; the 502 comes
		// once it is over.
		const wait = 3 * time.Second
		f, _ := newClockFixture(t, servertest.WithOptions(func(o *server.Options) { o.PreviewWait = wait }))
		idle := freePort(t)
		m, _ := f.webTask(t, "quiet", fmt.Sprintf("  - name: idle\n    command: sleep 600\n    port: %d\n", idle))
		q := f.previewOf(t, m, idle)
		start := time.Now()
		got := f.through(t, http.MethodGet, q.URL, "/", "")
		took := time.Since(start)
		if got.status != http.StatusBadGateway || !strings.HasPrefix(got.errorOf(), "preview unreachable: ") {
			t.Fatalf("a port nothing listens on: status %d %q, want 502 preview unreachable", got.status, got.errorOf())
		}
		sandboxed(t, got)
		if took < wait || took > wait+15*time.Second {
			t.Fatalf("the 502 came after %v, want about %v", took, wait)
		}
	})

	t.Run("service", func(t *testing.T) {
		t.Parallel()
		n, port := f.webTask(t, "web", "")
		p := f.previewOf(t, n, port)
		got := f.through(t, http.MethodGet, p.URL, "/hello?x=1", "")
		if got.status != http.StatusOK || got.header.Get("X-Fake-Web") != fmt.Sprint(port) || got.body != "GET /hello?x=1\n" {
			t.Fatalf("GET through the preview: %d %v %q", got.status, got.header, got.body)
		}
		sandboxed(t, got)
		if got := f.through(t, http.MethodGet, p.URL, "/status/418", ""); got.status != http.StatusTeapot {
			t.Fatalf("the service's status was not passed through: %d", got.status)
		}
		if got := f.through(t, http.MethodPost, p.URL, "/echo", "payload"); got.status != http.StatusOK || got.body != "POST /echo\npayload" {
			t.Fatalf("POST through the preview: %d %q", got.status, got.body)
		}

		// A request in flight holds the task awake.
		done := make(chan proxied, 1)
		go func() { done <- f.through(t, http.MethodGet, p.URL, "/sleep/3", "") }()
		time.Sleep(time.Second)
		clock.Advance(31 * time.Minute)
		f.sleepCheck(t)
		f.wantState(t, n, "idle", "while a preview request is in flight")
		if got := <-done; got.status != http.StatusOK {
			t.Fatalf("the slow request: status %d", got.status)
		}

		// A request wakes an asleep task and counts as a client action.
		f.putToSleep(t, clock, n)
		start := time.Now()
		got = f.through(t, http.MethodGet, p.URL, "/after", "")
		if got.status != http.StatusOK || got.body != "GET /after\n" || time.Since(start) > 30*time.Second {
			t.Fatalf("a preview of the asleep task: %d %q after %v", got.status, got.body, time.Since(start))
		}
		if !f.storedTime(t, n, "last_client_at").Equal(clock.Now()) {
			t.Fatalf("the last client action is %v, want %v", f.storedTime(t, n, "last_client_at"), clock.Now())
		}
		if indexOf(f.storedEvents(t, n), "notice", "woken by a preview") < 0 {
			t.Fatalf("no notice %q: %v", "woken by a preview", noticesOf(f.storedEvents(t, n)))
		}
	})
}

// ticketHash is how a ticket is stored.
func ticketHash(ticket string) string {
	sum := sha256.Sum256([]byte(ticket))
	return hex.EncodeToString(sum[:])
}

func TestPreview_BadTickets(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)
	n, port := f.webTask(t, "web", "")
	archived, archivedPort := f.webTask(t, "other", "")

	notFound := func(what, u string) {
		t.Helper()
		got := f.through(t, http.MethodGet, u, "/", "")
		if got.status != http.StatusNotFound || got.errorOf() != "preview not found" || got.header.Get("X-Fake-Web") != "" {
			t.Fatalf("%s: status %d %q, want 404 preview not found", what, got.status, got.errorOf())
		}
	}
	notFound("an unknown ticket", "/p/"+base64.RawURLEncoding.EncodeToString(make([]byte, 32))+"/")

	gone := f.previewOf(t, archived, archivedPort)
	if r := f.archive(t, archived); r.Status != http.StatusOK {
		t.Fatalf("archiving: status %d: %s", r.Status, r.Body)
	}
	notFound("a ticket of an archived task", gone.URL)

	terminal := base64.RawURLEncoding.EncodeToString([]byte("a terminal ticket of thirty-two!"))
	if _, err := f.s.DB().SqlDB.Exec(
		`INSERT INTO outpost_tickets (ticket_hash, kind, task_number, user_id, port, expires_at) VALUES (?, 'terminal', ?, ?, NULL, ?)`,
		ticketHash(terminal), n, f.memberID, rfc(clock.Now().Add(5*time.Minute)),
	); err != nil {
		t.Fatal(err)
	}
	notFound("a terminal ticket", "/p/"+terminal+"/")

	p := f.previewOf(t, n, port)
	opened := clock.Now()
	clock.Set(opened.Add(8*time.Hour - time.Second))
	if got := f.through(t, http.MethodGet, p.URL, "/", ""); got.status != http.StatusOK {
		t.Fatalf("a ticket a second before its expiry: status %d %q", got.status, got.body)
	}
	clock.Set(opened.Add(8*time.Hour + time.Second))
	notFound("an expired ticket", p.URL)
}

func TestPreview_WakesATaskFallingAsleep(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)
	n, port := f.webTask(t, "web", "")
	p := f.previewOf(t, n, port)

	// The sleep check decides to sleep the task and is held while it
	// removes the container; the task is still idle meanwhile.
	started, release := f.eng.HoldRemove()
	defer release()
	clock.Advance(31 * time.Minute)
	slept := make(chan error, 1)
	go func() { slept <- f.s.Tasks().RunSleepCheck(f.runCtx()) }()
	<-started
	done := make(chan proxied, 1)
	go func() { done <- f.through(t, http.MethodGet, p.URL, "/during", "") }()
	time.Sleep(time.Second)
	release()
	if err := <-slept; err != nil {
		t.Fatalf("the sleep check: %v", err)
	}
	got := <-done
	if got.status != http.StatusOK || got.body != "GET /during\n" {
		t.Fatalf("a preview request while the task fell asleep: %d %q", got.status, got.body)
	}
	if indexOf(f.storedEvents(t, n), "notice", "woken by a preview") < 0 {
		t.Fatalf("no notice %q: %v", "woken by a preview", noticesOf(f.storedEvents(t, n)))
	}
}

func TestTickets_RefusedToTheSessionToken(t *testing.T) {
	t.Parallel()
	f, _ := newClockFixture(t)
	n, port := f.webTask(t, "web", "")
	tok := f.sessionToken(t, n)
	for _, r := range []struct {
		what string
		path string
		body map[string]any
	}{
		{"a preview", taskPath(n, "previews"), map[string]any{"port": port}},
		{"a terminal", taskPath(n, "terminal"), nil},
	} {
		res := f.s.Do(t, http.MethodPost, r.path, tok, r.body)
		if res.Status != http.StatusForbidden || res.ErrorMessage() != "a session token cannot open previews or terminals" {
			t.Fatalf("%s opened with the session token: status %d %q, want 403", r.what, res.Status, res.ErrorMessage())
		}
	}
	var tickets int
	if err := f.s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_tickets`).Scan(&tickets); err != nil {
		t.Fatal(err)
	}
	if tickets != 0 {
		t.Fatalf("%d tickets were minted for the session token", tickets)
	}
}

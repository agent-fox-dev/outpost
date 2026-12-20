package tasks_test

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// loginShell is the command line of a terminal.
var loginShell = []string{"sh", "-lc", "exec ${SHELL:-sh} -l"}

// terminalAnswer is a terminal as POST /tasks/{n}/terminal answers it.
type terminalAnswer struct {
	URL       string `json:"url"`
	ExpiresAt string `json:"expires_at"`
}

// openTerminal asks for a terminal of task n with the member's key,
// failing the test on anything but 201.
func (f *fixture) openTerminal(t *testing.T, n int64) terminalAnswer {
	t.Helper()
	r := f.s.Do(t, http.MethodPost, taskPath(n, "terminal"), f.memberKey, nil)
	if r.Status != http.StatusCreated {
		t.Fatalf("opening a terminal of task %d: status %d: %s", n, r.Status, r.Body)
	}
	var a terminalAnswer
	r.JSON(t, &a)
	return a
}

// dialTerminal dials the WebSocket of the terminal path u; on a refusal it
// answers the HTTP status and the API's message.
func (f *fixture) dialTerminal(t *testing.T, u string, wait time.Duration) (*websocket.Conn, int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.s.URL, "http")+u, nil)
	if err == nil {
		t.Cleanup(func() { _ = conn.CloseNow() })
		return conn, http.StatusSwitchingProtocols, ""
	}
	if resp == nil {
		t.Fatalf("dialing %s: %v", u, err)
	}
	body, _ := io.ReadAll(resp.Body)
	r := servertest.Response{Status: resp.StatusCode, Header: resp.Header, Body: body}
	return nil, resp.StatusCode, r.ErrorMessage()
}

// refused fails the test unless dialing u answers 404 "terminal not
// found".
func (f *fixture) refused(t *testing.T, what, u string) {
	t.Helper()
	if conn, status, msg := f.dialTerminal(t, u, 10*time.Second); conn != nil || status != http.StatusNotFound || msg != "terminal not found" {
		t.Fatalf("%s: status %d %q, want 404 terminal not found", what, status, msg)
	}
}

// readUntil reads the terminal's output until it holds every one of want,
// failing the test after 20 s.
func readUntil(t *testing.T, conn *websocket.Conn, want ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var out strings.Builder
	for {
		holds := true
		for _, w := range want {
			holds = holds && strings.Contains(out.String(), w)
		}
		if holds {
			return out.String()
		}
		typ, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("reading the terminal for %q: %v; read %q", want, err, out.String())
		}
		if typ == websocket.MessageBinary {
			out.Write(data)
		}
	}
}

// terminalExecs are the terminal execs of task n.
func (f *fixture) terminalExecs(n int64) []enginetest.ExecRecord {
	var out []enginetest.ExecRecord
	for _, e := range f.execsOf(n) {
		if slices.Equal(e.Cmd, loginShell) {
			out = append(out, e)
		}
	}
	return out
}

func TestTerminal_Session(t *testing.T) {
	t.Parallel()

	t.Run("session", func(t *testing.T) {
		t.Parallel()
		terminalSession(t)
	})

	t.Run("asleep", func(t *testing.T) {
		t.Parallel()
		terminalOfAnAsleepTask(t)
	})

	t.Run("after a restart", func(t *testing.T) {
		t.Parallel()
		terminalAfterARestart(t)
	})

	t.Run("does not come up", func(t *testing.T) {
		t.Parallel()
		terminalThatDoesNotComeUp(t)
	})

	t.Run("a Driver's", func(t *testing.T) {
		t.Parallel()
		terminalOfADriver(t)
	})
}

// terminalOfADriver has a Driver open the terminal: their ticket is
// honoured while they hold the role.
func terminalOfADriver(t *testing.T) {
	f, _ := newClockFixture(t)
	f.gitWorkspace(t, "web", nil)
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n, "idle")
	driverID, driverKey := f.s.MakeMember(t, "driver")
	f.setGrant(t, n, driverID, "driver")
	open := func() terminalAnswer {
		t.Helper()
		r := f.s.Do(t, http.MethodPost, taskPath(n, "terminal"), driverKey, nil)
		if r.Status != http.StatusCreated {
			t.Fatalf("a Driver opening a terminal: status %d: %s", r.Status, r.Body)
		}
		var a terminalAnswer
		r.JSON(t, &a)
		return a
	}
	first, second := open(), open()
	conn, status, msg := f.dialTerminal(t, first.URL, 70*time.Second)
	if conn == nil {
		t.Fatalf("dialing a Driver's terminal: status %d %q", status, msg)
	}
	if err := conn.Write(context.Background(), websocket.MessageBinary, []byte("echo driven\n")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, conn, "driven\r\n")
	_ = conn.CloseNow()
	f.setGrant(t, n, driverID, "watcher")
	f.refused(t, "the ticket of a Driver made a Watcher", second.URL)
}

// terminalSession opens a terminal of an idle task and checks the ticket,
// the shell, the hold it keeps, and the tickets it refuses.
func terminalSession(t *testing.T) {
	f, clock := newClockFixture(t)
	f.gitWorkspace(t, "web", nil)
	f.sealSecret(t, "member", f.memberID, "TERM_SECRET", "s3cret", nil)
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n, "idle")

	r := f.s.Do(t, http.MethodPost, taskPath(n, "terminal"), f.memberKey, nil)
	if r.Status != http.StatusCreated {
		t.Fatalf("opening a terminal: status %d: %s", r.Status, r.Body)
	}
	var fields map[string]any
	r.JSON(t, &fields)
	if got := sortedKeys(fields); strings.Join(got, ",") != "expires_at,url" {
		t.Fatalf("a terminal has the fields %v", got)
	}
	var a terminalAnswer
	r.JSON(t, &a)
	ticket, ok := strings.CutPrefix(a.URL, "/t/")
	if raw, err := base64.RawURLEncoding.DecodeString(ticket); !ok || err != nil || len(raw) < 16 {
		t.Fatalf("the terminal URL is %q", a.URL)
	}
	if !at(t, a.ExpiresAt).Equal(clock.Now().Add(5 * time.Minute)) {
		t.Fatalf("the terminal expires at %s, want %v", a.ExpiresAt, clock.Now().Add(5*time.Minute))
	}

	conn, status, msg := f.dialTerminal(t, a.URL, 70*time.Second)
	if conn == nil {
		t.Fatalf("dialing the terminal: status %d %q", status, msg)
	}
	ctx := context.Background()
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"resize": {"cols": 120, "rows": 40}}`)); err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageBinary, []byte("echo hi; tput cols\n")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, conn, "hi\r\n", "120")

	// While connected the task does not sleep.
	clock.Advance(31 * time.Minute)
	f.sleepCheck(t)
	f.wantState(t, n, "idle", "while a terminal is connected")

	execs := f.terminalExecs(n)
	if len(execs) != 1 {
		t.Fatalf("%d terminal execs, want 1", len(execs))
	}
	e := execs[0]
	if !e.TTY || e.User != agentUser || e.Workdir != repoDir || e.Env["TERM"] != "xterm-256color" ||
		e.Env["HOME"] != homeDir || e.Env["TERM_SECRET"] != "s3cret" {
		t.Fatalf("the terminal exec is %+v", e)
	}
	for _, v := range []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "OPENAI_API_KEY", "CODEX_API_KEY"} {
		if _, ok := e.Env[v]; ok {
			t.Fatalf("the terminal was given the agent's credential variable %s", v)
		}
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
	f.refused(t, "a used ticket", a.URL)

	for _, age := range []time.Duration{4 * time.Minute, 5 * time.Minute} {
		a := f.openTerminal(t, n)
		clock.Advance(age)
		conn, status, msg := f.dialTerminal(t, a.URL, 70*time.Second)
		if conn == nil {
			t.Fatalf("a ticket %v old: status %d %q", age, status, msg)
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}
	old := f.openTerminal(t, n)
	clock.Advance(5*time.Minute + time.Second)
	f.refused(t, "a ticket 5 minutes and 1 second old", old.URL)
	f.refused(t, "an unknown ticket", "/t/"+base64.RawURLEncoding.EncodeToString(make([]byte, 32)))

	preview := base64.RawURLEncoding.EncodeToString([]byte("a preview ticket of thirty-two!!"))
	if _, err := f.s.DB().SqlDB.Exec(
		`INSERT INTO outpost_tickets (ticket_hash, kind, task_number, user_id, port, expires_at) VALUES (?, 'preview', ?, ?, 8080, ?)`,
		ticketHash(preview), n, f.memberID, rfc(clock.Now().Add(time.Hour)),
	); err != nil {
		t.Fatal(err)
	}
	f.refused(t, "a preview ticket", "/t/"+preview)
}

// terminalOfAnAsleepTask checks that a terminal wakes an asleep task.
func terminalOfAnAsleepTask(t *testing.T) {
	f, clock := newClockFixture(t)
	f.gitWorkspace(t, "web", nil)
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n, "idle")
	f.putToSleep(t, clock, n)

	start := time.Now()
	a := f.openTerminal(t, n)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("opening a terminal of an asleep task took %v", took)
	}
	conn, status, msg := f.dialTerminal(t, a.URL, 70*time.Second)
	if conn == nil {
		t.Fatalf("dialing the woken task's terminal: status %d %q", status, msg)
	}
	if took := time.Since(start); took > 60*time.Second {
		t.Fatalf("the woken task's terminal came after %v", took)
	}
	if err := conn.Write(context.Background(), websocket.MessageBinary, []byte("echo awake\n")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, conn, "awake\r\n")
	eventually(t, "the notice woken by the terminal", func() bool {
		return indexOf(f.storedEvents(t, n), "notice", "woken by the terminal") >= 0
	})
}

// terminalThatDoesNotComeUp checks the 502 of a task that does not come
// up within 60 s.
func terminalThatDoesNotComeUp(t *testing.T) {
	// The wait is shortened to keep the test fast; the 502 comes once it
	// is over.
	const wait = 3 * time.Second
	f, _ := newClockFixture(t, servertest.WithOptions(func(o *server.Options) { o.MaxAwake, o.TerminalWait = 1, wait }))
	f.gitWorkspace(t, "web", nil)
	first := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, first, "idle")
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.wantState(t, n, "queued", "behind the awake limit")

	a := f.openTerminal(t, n)
	start := time.Now()
	conn, status, msg := f.dialTerminal(t, a.URL, wait+30*time.Second)
	took := time.Since(start)
	if conn != nil || status != http.StatusBadGateway || !strings.HasPrefix(msg, "terminal unavailable: ") {
		t.Fatalf("a task that does not come up: status %d %q, want 502 terminal unavailable", status, msg)
	}
	if took < wait || took > wait+15*time.Second {
		t.Fatalf("the 502 came after %v, want about %v", took, wait)
	}
}

// terminalAfterARestart checks that the terminal of a task left idle by a
// restarted server still gets the session's secrets.
func terminalAfterARestart(t *testing.T) {
	configDir, dataDir := t.TempDir(), t.TempDir()
	f, _ := newClockFixture(t, servertest.WithDirs(configDir, dataDir))
	f.gitWorkspace(t, "web", nil)
	f.sealSecret(t, "member", f.memberID, "TERM_SECRET", "s3cret", nil)
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n, "idle")
	g := f.restart(t, configDir, dataDir)

	a := g.openTerminal(t, n)
	conn, status, msg := g.dialTerminal(t, a.URL, 70*time.Second)
	if conn == nil {
		t.Fatalf("dialing the terminal after a restart: status %d %q", status, msg)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
	execs := g.terminalExecs(n)
	if len(execs) != 1 || execs[0].Env["TERM_SECRET"] != "s3cret" {
		t.Fatalf("the terminal after a restart ran with %+v, want the secret TERM_SECRET", execs)
	}
}

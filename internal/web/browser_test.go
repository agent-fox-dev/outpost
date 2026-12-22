package web_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/notify"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil"
	"github.com/agent-fox-dev/outpost/internal/web/webtest"
)

// The browser tests run one at a time: each starts Chrome, and several at
// once load the machine enough to slow the other packages' tests.

// fixture is a server whose external_url is its own address, with member A
// and B, an Admin.
type fixture struct {
	srv   *servertest.Server
	clock *servertest.Clock
	aKey  string
	bKey  string
}

func newFixture(t *testing.T, opts ...servertest.Option) *fixture {
	t.Helper()
	clock := servertest.NewClock()
	srv := servertest.New(t, append([]servertest.Option{servertest.WithClock(clock), servertest.WithSelfExternalURL()}, opts...)...)
	_, aKey := srv.MakeMember(t, "ada")
	_, bKey := srv.MakeAdmin(t, "bob")
	return &fixture{srv: srv, clock: clock, aKey: aKey, bKey: bKey}
}

// signedIn is a browser on the fixture's server holding the key.
func (f *fixture) signedIn(t *testing.T, key string) *webtest.B {
	t.Helper()
	b := webtest.Browser(t, f.srv.URL)
	b.SignIn(key)
	return b
}

var stateRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

// authorizeVisit is the last request the browser sent to the provider's
// authorize endpoint, and its query.
func authorizeVisit(t *testing.T, b *webtest.B, fake *testutil.FakeOAuth) url.Values {
	t.Helper()
	deadline := time.Now().Add(webtest.Wait)
	for {
		reqs := b.Requests()
		for i := len(reqs) - 1; i >= 0; i-- {
			if strings.HasPrefix(reqs[i].URL, fake.AuthorizeURL()) {
				u, err := url.Parse(reqs[i].URL)
				if err != nil {
					t.Fatal(err)
				}
				return u.Query()
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the browser never reached the provider")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// callbacks are the POSTs of /api/v1/auth/callback the browser sent.
func callbacks(b *webtest.B) []webtest.Request {
	var out []webtest.Request
	for _, r := range b.Requests() {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL, "/api/v1/auth/callback") {
			out = append(out, r)
		}
	}
	return out
}

func storage(b *webtest.B, which, key string) string {
	var v *string
	b.Eval(fmt.Sprintf("%s.getItem(%q)", which, key), &v)
	if v == nil {
		return ""
	}
	return *v
}

func path(b *webtest.B) string {
	var p string
	b.Eval("location.pathname", &p)
	return p
}

func TestSignIn(t *testing.T) {
	gh2 := testutil.NewFakeOAuth(t)
	f := newFixture(t, servertest.WithOAuthProvider("gh2", gh2))
	callbackURI := f.srv.URL + "/ui/callback"

	// The sign-in page lists both providers; choosing one goes to its
	// authorize URL with one redirect_uri and one state, the state kept in
	// sessionStorage alone.
	b := webtest.Browser(t, f.srv.URL)
	b.Open("/ui/")
	b.Until(`location.pathname === '/ui/signin'`)
	b.WaitText("Sign in with github")
	b.WaitText("Sign in with gh2")
	b.ClickText("button", "Sign in with gh2")
	q := authorizeVisit(t, b, gh2)
	if len(q["redirect_uri"]) != 1 || q.Get("redirect_uri") != callbackURI {
		t.Fatalf("redirect_uri %v, want one, %s", q["redirect_uri"], callbackURI)
	}
	if len(q["state"]) != 1 || !stateRE.MatchString(q.Get("state")) {
		t.Fatalf("state %v, want one of 32 hex characters", q["state"])
	}
	first := q.Get("state")
	b.Open("/ui/signin")
	if got := storage(b, "sessionStorage", "outpost.state"); got != first {
		t.Fatalf("sessionStorage holds the state %q, want %q", got, first)
	}
	var local string
	b.Eval("JSON.stringify(Object.assign({}, localStorage))", &local)
	if strings.Contains(local, first) {
		t.Fatalf("localStorage holds the state: %s", local)
	}

	// A second sign-in draws another state.
	b.ClickText("button", "Sign in with gh2")
	deadline := time.Now().Add(webtest.Wait)
	for authorizeVisit(t, b, gh2).Get("state") == first && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if authorizeVisit(t, b, gh2).Get("state") == first {
		t.Fatal("a second sign-in used the same state")
	}

	// A callback with another state is refused, and the stored state is
	// read once.
	b.Open("/ui/callback?code=c&state=" + strings.Repeat("0", 32))
	b.WaitText("sign-in failed: state mismatch")
	if storage(b, "sessionStorage", "outpost.state") != "" {
		t.Error("the callback left the state in sessionStorage")
	}
	if len(sent(b, http.MethodPost, "/api/v1/auth/callback")) != 0 || storage(b, "localStorage", "outpost.key") != "" {
		t.Error("a callback with another state was sent on or stored a key")
	}

	// The state is crypto.getRandomValues' 16 bytes, in hex.
	fixed := webtest.Browser(t, f.srv.URL)
	fixed.OnNewDocument(`crypto.getRandomValues = (a) => { for (let i = 0; i < a.length; i++) a[i] = i; return a; };`)
	fixed.Open("/ui/signin")
	fixed.ClickText("button", "Sign in with gh2")
	if got := authorizeVisit(t, fixed, gh2).Get("state"); got != "000102030405060708090a0b0c0d0e0f" {
		t.Fatalf("state %q from bytes 0x00..0x0f", got)
	}

	// The provider sends the browser back: the callback posts the code and
	// keeps the key, and the page is the signed-in home.
	signIn := webtest.Browser(t, f.srv.URL)
	f.srv.OAuth.Next("ada", "ada@example.com")
	signIn.Open("/ui/signin")
	signIn.ClickText("button", "Sign in with github")
	sent := authorizeVisit(t, signIn, f.srv.OAuth)
	signIn.Until(`location.pathname === '/ui/tasks'`)
	posts := callbacks(signIn)
	if len(posts) != 1 {
		t.Fatalf("%d POSTs of /auth/callback, want 1", len(posts))
	}
	var body struct {
		Provider    string `json:"provider"`
		Code        string `json:"code"`
		RedirectURI string `json:"redirect_uri"`
		Expires     int    `json:"expires"`
	}
	if err := json.Unmarshal([]byte(posts[0].Body), &body); err != nil {
		t.Fatalf("the callback's body %q: %v", posts[0].Body, err)
	}
	if body.Provider != "github" || body.Expires != 30 || body.RedirectURI != sent.Get("redirect_uri") || body.Code == "" {
		t.Fatalf("the callback sent %+v, the provider was sent redirect_uri %s", body, sent.Get("redirect_uri"))
	}
	if storage(signIn, "localStorage", "outpost.key") == "" {
		t.Fatal("localStorage holds no API key")
	}
	signIn.Click(`button[aria-label="Account"]`)
	signIn.WaitText("ada@example.com")
	if menu := textOf(signIn, `[role="menu"]`); !strings.Contains(menu, "ada\n") {
		t.Errorf("the account menu shows %q, want the username ada", menu)
	}

	// The callback's URL used again: its state is gone.
	var callbackURL string
	for _, r := range signIn.Requests() {
		if strings.HasPrefix(r.URL, callbackURI+"?") {
			callbackURL = strings.TrimPrefix(r.URL, f.srv.URL)
		}
	}
	key := storage(signIn, "localStorage", "outpost.key")
	signIn.Open(callbackURL)
	signIn.WaitText("sign-in failed: state mismatch")
	if len(callbacks(signIn)) != 1 || storage(signIn, "localStorage", "outpost.key") != key {
		t.Fatal("a used state signed in again")
	}

	// A fresh session holds no state.
	fresh := webtest.Browser(t, f.srv.URL)
	fresh.Open("/ui/callback?code=c&state=" + first)
	fresh.WaitText("sign-in failed: state mismatch")
	if len(callbacks(fresh)) != 0 || storage(fresh, "localStorage", "outpost.key") != "" {
		t.Fatal("a callback without a stored state signed in")
	}

	// /ui/ shows /ui/tasks in place of itself.
	var before, after int
	signIn.Eval("history.length", &before)
	signIn.Open("/ui/")
	signIn.Until(`location.pathname === '/ui/tasks'`)
	signIn.Eval("history.length", &after)
	if after != before+1 {
		t.Errorf("history grew by %d opening /ui/, want 1", after-before)
	}

	// Signing out removes the key and shows the sign-in page, sending
	// nothing but the sign-in page's list of providers.
	signIn.WaitText("Tasks")
	n := len(signIn.Requests())
	signIn.Click(`button[aria-label="Account"]`)
	signIn.ClickText(`[role="menuitem"]`, "Sign out")
	signIn.Until(`location.pathname === '/ui/signin'`)
	signIn.WaitText("Sign in with github")
	if storage(signIn, "localStorage", "outpost.key") != "" {
		t.Error("signing out left the key")
	}
	for _, r := range signIn.Requests()[n:] {
		if strings.Contains(r.URL, "/api/") && !(r.Method == http.MethodGet && strings.HasSuffix(r.URL, "/api/v1/auth/providers")) {
			t.Errorf("signing out sent %s %s", r.Method, r.URL)
		}
	}

	// A sign-in started from a page returns there.
	signIn.Open("/ui/items")
	signIn.Until(`location.pathname === '/ui/signin'`)
	if got := storage(signIn, "sessionStorage", "outpost.returnTo"); got != "/ui/items" {
		t.Fatalf("outpost.returnTo %q, want /ui/items", got)
	}
	f.srv.OAuth.Next("ada", "ada@example.com")
	signIn.ClickText("button", "Sign in with github")
	signIn.Until(`location.pathname === '/ui/items' && localStorage.getItem('outpost.key')`)
	if storage(signIn, "sessionStorage", "outpost.returnTo") != "" {
		t.Error("the callback left outpost.returnTo")
	}
}

// logBuffer collects the server's request log.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestInvite(t *testing.T) {
	// Not parallel: the request log is logrus's, which is global.
	var log logBuffer
	logrus.SetOutput(&log)
	t.Cleanup(func() { logrus.SetOutput(os.Stderr) })
	f := newFixture(t, servertest.WithLogLevel("info"))

	// A signed-in person who is not a member joins.
	_, cKey := f.srv.SignIn(t, "cyd", "cyd@example.com")
	member := f.srv.CreateInvite(t, f.bKey, "member")
	b := f.signedIn(t, cKey)
	b.Open("/ui/invite/" + member.Token)
	b.WaitText("You joined " + servertest.TeamName + " as member")

	// A used invite shows the API's message.
	_, dKey := f.srv.SignIn(t, "dee", "dee@example.com")
	used := f.signedIn(t, dKey)
	used.Open("/ui/invite/" + member.Token)
	used.WaitText("invite already used")

	// Signed out, the page signs in first and comes back.
	later := f.srv.CreateInvite(t, f.bKey, "member")
	out := webtest.Browser(t, f.srv.URL)
	out.Open("/ui/invite/" + later.Token)
	out.Until(`location.pathname === '/ui/signin'`)
	f.srv.OAuth.Next("eve", "eve@example.com")
	out.ClickText("button", "Sign in with github")
	out.Until(`location.pathname === '/ui/invite/` + later.Token + `'`)
	out.WaitText("You joined " + servertest.TeamName + " as member")

	// An admin invite says so.
	admin := f.srv.CreateInvite(t, f.bKey, "admin")
	_, gKey := f.srv.SignIn(t, "gil", "gil@example.com")
	adm := f.signedIn(t, gKey)
	adm.Open("/ui/invite/" + admin.Token)
	adm.WaitText("You joined " + servertest.TeamName + " as admin")

	// /join/<token> leads to the page; no path with a token is logged.
	resp, _ := get(t, f.srv.URL+"/join/"+admin.Token)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("GET /join/<token>: %s", resp.Status)
	}
	deadline := time.Now().Add(5 * time.Second)
	for (!strings.Contains(log.String(), "/join/{token}") || strings.Count(log.String(), "/ui/invite/{token}") < 4) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(log.String(), "/join/{token}") || !strings.Contains(log.String(), "/ui/invite/{token}") {
		t.Fatalf("the log names neither /join/{token} nor /ui/invite/{token}:\n%s", log.String())
	}
	for _, tok := range []string{member.Token, later.Token, admin.Token} {
		if strings.Contains(log.String(), tok) {
			t.Fatalf("the log holds an invite token:\n%s", log.String())
		}
	}
}

// tabs are the sections of the header, in order, by the paths they cover.
var tabs = []string{"Tasks", "Items", "Needs you", "Settings"}

func TestShell(t *testing.T) {
	f := newFixture(t)
	b := f.signedIn(t, f.aKey)
	for _, row := range []struct{ path, current string }{
		{"/ui/tasks", "Tasks"},
		{"/ui/tasks/1", "Tasks"},
		{"/ui/tasks/1/diff", "Tasks"},
		{"/ui/tasks/1/terminal", "Tasks"},
		{"/ui/items", "Items"},
		{"/ui/items/1", "Items"},
		{"/ui/inbox", "Needs you"},
		{"/ui/settings", "Settings"},
	} {
		b.Open(row.path)
		b.Until(`document.querySelector('.shell')`)
		var got struct {
			Headers int
			Tabs    []string
			Current []string
		}
		b.Eval(`({
			Headers: document.querySelectorAll('.site-header').length,
			Tabs: [...document.querySelectorAll('.site-header .site-nav a')].map(a => a.innerText.trim()),
			Current: [...document.querySelectorAll('.site-nav [aria-current="page"]')].map(a => a.innerText.trim()),
		})`, &got)
		if got.Headers != 1 || strings.Join(got.Tabs, ",") != strings.Join(tabs, ",") {
			t.Errorf("%s: %d headers with the tabs %v, want one with %v", row.path, got.Headers, got.Tabs, tabs)
		}
		if len(got.Current) != 1 || got.Current[0] != row.current {
			t.Errorf("%s: the current tab is %v, want %s", row.path, got.Current, row.current)
		}
	}

	// A path whose parameter does not decode is a page not found.
	for _, p := range []string{"/ui/tasks/%E0", "/ui/settings/workspaces/%C3%28"} {
		b.Open(p)
		b.Until(`document.querySelector('#root').childElementCount > 0`)
		b.WaitText("Not found")
		if count(b, ".shell") != 1 {
			t.Errorf("%s shows no frame", p)
		}
	}

	for _, p := range []string{"/ui/signin", "/ui/callback", "/ui/invite/abc"} {
		b.Open(p)
		b.Until(`document.querySelector('#root').childElementCount > 0`)
		var shells int
		b.Eval(`document.querySelectorAll('.shell').length`, &shells)
		if shells != 0 {
			t.Errorf("%s shows the frame", p)
		}
	}

	b.SignIn(f.aKey)
	b.Open("/ui/items")
	b.Click(`button[aria-label="Account"]`)
	b.WaitText("ada@example.com")
	var menu string
	b.Eval(`document.querySelector('[role="menu"]').innerText`, &menu)
	if !strings.Contains(menu, "ada\n") {
		t.Errorf("the account menu shows %q, want the username ada", menu)
	}
	b.ClickText(`[role="menuitem"]`, "Settings")
	b.Until(`location.pathname === '/ui/settings'`)
}

func TestColorScheme(t *testing.T) {
	theme, err := os.ReadFile("../../web/src/theme.css")
	if err != nil {
		t.Fatal(err)
	}
	backgrounds := regexp.MustCompile(`--background:\s*([^;]+);`).FindAllSubmatch(theme, -1)
	if len(backgrounds) < 2 {
		t.Fatalf("theme.css defines --background %d times", len(backgrounds))
	}
	light, dark := string(backgrounds[0][1]), string(backgrounds[1][1])

	f := newFixture(t)
	b := f.signedIn(t, f.aKey)
	computed := func(value string) string {
		var c string
		b.Eval(fmt.Sprintf(`(() => { const d = document.createElement('div'); d.style.backgroundColor = %q; document.body.append(d); const c = getComputedStyle(d).backgroundColor; d.remove(); return c; })()`, value), &c)
		return c
	}
	body := func() string {
		var c string
		b.Eval(`getComputedStyle(document.body).backgroundColor`, &c)
		return c
	}

	b.ColorScheme("light")
	b.Open("/ui/tasks")
	b.Until(`document.querySelector('.shell')`)
	lightBody, lightWant := body(), computed(light)
	b.ColorScheme("dark")
	b.Open("/ui/tasks")
	b.Until(`document.querySelector('.shell')`)
	darkBody, darkWant := body(), computed(dark)
	if lightBody != lightWant || darkBody != darkWant || lightBody == darkBody {
		t.Fatalf("the body is %s in light (want %s) and %s in dark (want %s)", lightBody, lightWant, darkBody, darkWant)
	}

	var switches int
	b.Eval(`[...document.querySelectorAll('body *')].filter(e => e.classList.contains('dark') || ['Dark', 'Theme', 'Appearance'].includes(e.innerText.trim())).length`, &switches)
	if switches != 0 {
		t.Errorf("the page offers a theme switch (%d elements)", switches)
	}
	b.Click(`button[aria-label="Account"]`)
	b.WaitText("ada@example.com")
	var items []string
	b.Eval(`[...document.querySelector('[role="menu"]').querySelectorAll('[role="menuitem"]')].map(e => e.innerText.trim())`, &items)
	if strings.Join(items, ",") != "Settings,Sign out" {
		t.Errorf("the account menu offers %v, want Settings and Sign out", items)
	}
	var label string
	b.Eval(`document.querySelector('[role="menu"]').innerText`, &label)
	if strings.Count(strings.TrimSpace(label), "\n") != 3 {
		t.Errorf("the account menu holds %q, want the username, the email, Settings and Sign out", label)
	}
}

// shared is a server whose tasks run the fake agent on the local engine,
// with members A (login a), B, C and D and a Git workspace, its
// external_url its own address.
type shared struct {
	*servertest.Sessions
	clock *servertest.Clock
}

func newShared(t *testing.T) *shared {
	t.Helper()
	clock := servertest.NewClock()
	s := servertest.NewShared(t, servertest.WithClock(clock), servertest.WithSelfExternalURL())
	return &shared{Sessions: s, clock: clock}
}

// browser is a browser on the server signed in with the key.
func (s *shared) browser(t *testing.T, key string) *webtest.B {
	t.Helper()
	b := webtest.Browser(t, s.URL)
	b.SignIn(key)
	return b
}

// lastEventID is the id of the newest event.
func (s *shared) lastEventID(t *testing.T) int64 {
	t.Helper()
	var id int64
	if err := s.DB().SqlDB.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM outpost_events`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// sent are the requests of the browser with the method whose URL, without
// the origin, starts with the path.
func sent(b *webtest.B, method, path string) []webtest.Request {
	var out []webtest.Request
	for _, r := range b.Requests() {
		if r.Method == method && strings.HasPrefix(strings.TrimPrefix(r.URL, b.Origin()), path) {
			out = append(out, r)
		}
	}
	return out
}

// waitSent waits until the browser sent such a request, and returns the
// newest.
func waitSent(t *testing.T, b *webtest.B, method, path string) webtest.Request {
	t.Helper()
	deadline := time.Now().Add(webtest.Wait)
	for {
		if rs := sent(b, method, path); len(rs) > 0 {
			return rs[len(rs)-1]
		}
		if time.Now().After(deadline) {
			t.Fatalf("the browser never sent %s %s", method, path)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func header(r webtest.Request, name string) string {
	for k, v := range r.Headers {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

func TestTaskView(t *testing.T) {
	s := newShared(t)
	n := s.CreateTask(t, s.A.Key, "start")
	s.WaitState(t, n, "idle")
	a := s.browser(t, s.A.Key)
	a.Open(fmt.Sprintf("/ui/tasks/%d", n))
	a.WaitText("echo: start")

	// A message goes to the task, and its answer comes in live.
	a.Type(`textarea[name="message"]`, "hello")
	a.ClickText("button", "Send")
	if r := waitSent(t, a, http.MethodPost, "/api/v1/tasks/1/messages"); !strings.Contains(r.Body, `"hello"`) {
		t.Fatalf("the message sent %q", r.Body)
	}
	a.WaitText("echo: hello")

	// Stop, confirmed, ends the running turn.
	a.Type(`textarea[name="message"]`, "sleep 30")
	a.ClickText("button", "Send")
	s.WaitState(t, n, "working")
	a.ClickText("button", "Stop")
	a.Until(`document.querySelectorAll('[role="alertdialog"]').length === 1`)
	if len(sent(a, http.MethodPost, "/api/v1/tasks/1/stop")) != 0 {
		t.Fatal("Stop was sent before it was confirmed")
	}
	a.ClickText(`[role="alertdialog"] button`, "Stop")
	waitSent(t, a, http.MethodPost, "/api/v1/tasks/1/stop")
	a.WaitText("stopped by a")

	// A note waits for the next session.
	a.Type(`textarea[name="note"]`, "use the staging database")
	a.ClickText("button", "Add note")
	waitSent(t, a, http.MethodPost, "/api/v1/tasks/1/notes")
	a.WaitText("waits for the next session")

	// The owner shares the task with the team to watch.
	a.ClickText("button", "Share")
	a.ClickText(`[role="menuitem"]`, "Team can watch")
	if r := waitSent(t, a, http.MethodPut, "/api/v1/tasks/1/access"); !strings.Contains(r.Body, `"general":"team_watch"`) {
		t.Fatalf("Share sent %q", r.Body)
	}

	// B watches: no Send box and no Share, and the transcript follows A's
	// next turn.
	b := s.browser(t, s.B.Key)
	b.Open(fmt.Sprintf("/ui/tasks/%d", n))
	b.WaitText("echo: hello")
	var controls struct{ Send, Share int }
	b.Eval(`({Send: document.querySelectorAll('textarea[name="message"]').length, Share: [...document.querySelectorAll('button')].filter(e => e.innerText.trim() === 'Share').length})`, &controls)
	if controls.Send != 0 || controls.Share != 0 {
		t.Fatalf("a watcher sees %+v", controls)
	}
	s.SendMessage(t, s.A.Key, n, "again", "queue")
	b.WaitText("echo: again")

	// C drives: Send, and still no Share.
	if r := s.Do(t, http.MethodPut, fmt.Sprintf("/api/v1/tasks/%d/grants/c", n), s.A.Key, map[string]any{"role": "driver"}); r.Status != http.StatusOK {
		t.Fatalf("granting C: %d %s", r.Status, r.Body)
	}
	c := s.browser(t, s.C.Key)
	c.Open(fmt.Sprintf("/ui/tasks/%d", n))
	c.WaitText("echo: again")
	c.Eval(`({Send: document.querySelectorAll('textarea[name="message"]').length, Share: [...document.querySelectorAll('button')].filter(e => e.innerText.trim() === 'Share').length})`, &controls)
	if controls.Send != 1 || controls.Share != 0 {
		t.Fatalf("a driver sees %+v", controls)
	}

	// A takes over and is shown the push.
	s.WaitState(t, n, "idle")
	a.ClickText("button", "Take over")
	waitSent(t, a, http.MethodPost, "/api/v1/tasks/1/takeover")
	var repo string
	if err := s.DB().SqlDB.QueryRow(`SELECT repo FROM outpost_workspaces WHERE name = ?`, s.Workspace).Scan(&repo); err != nil {
		t.Fatal(err)
	}
	a.WaitText("git push " + repo + " HEAD:outpost/1")
}

func TestStream_Resumes(t *testing.T) {
	// Not parallel: DropStreams and RefuseStreams reach every server of
	// the process.
	s := newShared(t)
	n := s.CreateTask(t, s.A.Key, "start")
	s.WaitState(t, n, "idle")
	a := s.browser(t, s.A.Key)
	a.Open(fmt.Sprintf("/ui/tasks/%d", n))
	a.WaitText("echo: start")
	waitSent(t, a, http.MethodGet, "/api/v1/events")

	// The answer to a message shows within 2 s of the turn's end.
	s.SendMessage(t, s.A.Key, n, "hi", "queue")
	s.WaitState(t, n, "idle")
	ended := time.Now()
	a.WaitText("echo: hi")
	if d := time.Since(ended); d > 2*time.Second {
		t.Errorf("the answer showed %s after the turn ended", d)
	}

	// Dropped, the stream resumes after the last event it had, and the
	// events of a turn run meanwhile show once, in order.
	time.Sleep(300 * time.Millisecond)
	last := s.lastEventID(t)
	streams := len(sent(a, http.MethodGet, "/api/v1/events"))
	servertest.DropStreams()
	s.SendMessage(t, s.A.Key, n, "missed", "queue")
	a.WaitText("echo: missed")
	reconnects := sent(a, http.MethodGet, "/api/v1/events")[streams:]
	if len(reconnects) == 0 {
		t.Fatal("the stream did not reconnect")
	}
	if got := header(reconnects[0], "Last-Event-ID"); got != fmt.Sprint(last) {
		t.Errorf("the reconnect's Last-Event-ID is %q, want %d", got, last)
	}
	if got := header(reconnects[0], "Authorization"); got != "Bearer "+s.A.Key {
		t.Error("the reconnect carried no bearer key")
	}
	var text string
	a.Eval(`document.querySelector('.page').innerText`, &text)
	if strings.Count(text, "echo: missed") != 1 || strings.Index(text, "missed") > strings.Index(text, "echo: missed") {
		t.Errorf("the missed turn shows out of order or twice:\n%s", text)
	}

	// Refused, the reconnects wait 1, 2, 4 and then at most 5 s.
	streams = len(sent(a, http.MethodGet, "/api/v1/events"))
	servertest.RefuseStreams(4)
	defer servertest.RefuseStreams(0)
	servertest.DropStreams()
	deadline := time.Now().Add(20 * time.Second)
	for len(sent(a, http.MethodGet, "/api/v1/events")) < streams+5 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	tries := sent(a, http.MethodGet, "/api/v1/events")[streams:]
	if len(tries) < 5 {
		t.Fatalf("%d reconnects, want 5 (4 refused)", len(tries))
	}
	for i, want := range []float64{1, 2, 4, 5} {
		gap := tries[i+1].At.Sub(tries[i].At).Seconds()
		if gap < want-0.5 || gap > want+0.5 {
			t.Errorf("reconnect %d came %.1f s after the one before, want %.0f", i+1, gap, want)
		}
	}

	// One stream for the page, of every event the member sees.
	for _, r := range sent(a, http.MethodGet, "/api/v1/events") {
		if strings.Contains(r.URL, "task=") {
			t.Errorf("the page streams %s", r.URL)
		}
	}
}

func TestStream_Gone(t *testing.T) {
	// Not parallel: DropStreams and RefuseStreams reach every server of
	// the process.
	s := newShared(t)
	n := s.CreateTask(t, s.A.Key, "start")
	s.WaitState(t, n, "idle")
	a := s.browser(t, s.A.Key)
	a.Open(fmt.Sprintf("/ui/tasks/%d", n))
	a.WaitText("echo: start")
	waitSent(t, a, http.MethodGet, "/api/v1/events")

	// The stream carries a turn, so the page has an event N to resume after.
	s.SendMessage(t, s.A.Key, n, "ready", "queue")
	a.WaitText("echo: ready")
	time.Sleep(300 * time.Millisecond)

	// The stream is held off while events come and go.
	servertest.RefuseStreams(1000)
	defer servertest.RefuseStreams(0)
	servertest.DropStreams()
	s.SendMessage(t, s.A.Key, n, "meanwhile", "queue")
	s.WaitState(t, n, "idle")
	if err := events.Prune(context.Background(), s.DB(), s.clock.Advance(8*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	reads := len(sent(a, http.MethodGet, "/api/v1/tasks/1/transcript"))
	streams := len(sent(a, http.MethodGet, "/api/v1/events"))

	// Let through, the reconnect is told it is too old: the page says so,
	// reads the task again and streams afresh.
	servertest.RefuseStreams(0)
	a.WaitText("Some updates were missed; the page was reloaded")
	a.WaitText("echo: meanwhile")
	if len(sent(a, http.MethodGet, "/api/v1/tasks/1/transcript")) <= reads {
		t.Error("the view did not read the transcript again")
	}
	deadline := time.Now().Add(webtest.Wait)
	var fresh []webtest.Request
	for time.Now().Before(deadline) {
		tries := sent(a, http.MethodGet, "/api/v1/events")[streams:]
		fresh = nil
		for _, r := range tries {
			if header(r, "Last-Event-ID") == "" {
				fresh = append(fresh, r)
			}
		}
		if len(fresh) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(fresh) == 0 {
		t.Fatal("no stream was opened without Last-Event-ID after the 410")
	}
}

// now is the time as the store writes it.
func now() string { return time.Now().UTC().Format(audit.TimeLayout) }

// exec runs a statement on the server's database, failing the test on an
// error.
func (s *shared) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := s.DB().SqlDB.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// item stores an item of the owner in the workspace, in the state, with no
// step due, so that the item loop leaves it alone, and returns its number.
func (s *shared) item(t *testing.T, owner, title, state string) int64 {
	t.Helper()
	var n int64
	if err := s.DB().SqlDB.QueryRow(`SELECT COALESCE(MAX(number), 0) + 1 FROM outpost_items`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	s.exec(t, `INSERT INTO outpost_items (number, workspace_id, kind, title, text, state, owner_id, branch, created_at, updated_at)
		VALUES (?, ?, 'feature', ?, ?, ?, ?, ?, ?, ?)`, n, s.WorkspaceID(t), title, "Do "+title, state, owner, fmt.Sprintf("item-%d", n), now(), now())
	return n
}

// version stores version v of item n with the gate's and the review's
// states.
func (s *shared) version(t *testing.T, n, v int64, gate, review string) {
	t.Helper()
	s.exec(t, `INSERT INTO outpost_item_versions (item_number, version, sha, gate, review, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		n, v, fmt.Sprintf("%040d", v), gate, review, now())
}

// publish commits the change and the event together, as the server does.
func (s *shared) publish(t *testing.T, e events.Event, change func(tx *sql.Tx) error) {
	t.Helper()
	err := events.WithTx(context.Background(), s.DB().SqlDB, func(tx *sql.Tx) error {
		if change != nil {
			if err := change(tx); err != nil {
				return err
			}
		}
		if e.Type == "" {
			return nil
		}
		_, err := events.Publish(context.Background(), tx, e)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// moveItem moves item n to the state and publishes its item.state event.
func (s *shared) moveItem(t *testing.T, n int64, from, to string) {
	t.Helper()
	data, _ := json.Marshal(map[string]any{"number": n, "from": from, "to": to, "hold": nil, "event": "test"})
	s.publish(t, events.Event{Type: "item.state", Data: data}, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE outpost_items SET state = ? WHERE number = ?`, to, n)
		return err
	})
}

func TestItemView(t *testing.T) {
	// Not parallel: RefuseStreams and DropStreams reach every server of the
	// process.
	s := newShared(t)
	n := s.item(t, s.A.ID, "tidy the docs", "reviewing")
	s.version(t, n, 1, "passed", "pending")
	s.exec(t, `INSERT INTO outpost_item_lands (item_number, version, attempt, result, reason, created_at) VALUES (?, 1, 1, 'conflict', 'README.md', ?)`, n, now())
	for _, text := range []string{"first note", "second note"} {
		if r := s.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/items/%d/notes", n), s.A.Key, map[string]any{"text": text}); r.Status != http.StatusCreated && r.Status != http.StatusOK {
			t.Fatalf("a note: %d %s", r.Status, r.Body)
		}
	}
	page := fmt.Sprintf("/ui/items/%d", n)
	a := s.browser(t, s.A.Key)
	a.Open(page)
	a.WaitText("version 1 · gate passed · review pending")
	a.WaitText("attempt 1 · conflict")
	a.WaitText("No decisions for you")
	var thread string
	a.Eval(`document.querySelector('.page').innerText`, &thread)
	if i, j := strings.Index(thread, "first note"), strings.Index(thread, "second note"); i < 0 || j < i {
		t.Fatalf("the thread does not list the notes in order:\n%s", thread)
	}
	waitSent(t, a, http.MethodGet, "/api/v1/events")
	time.Sleep(300 * time.Millisecond)

	// A version, a land and a decision for the viewer come silently; the
	// item's move reads them.
	s.version(t, n, 2, "passed", "passed")
	s.exec(t, `INSERT INTO outpost_item_lands (item_number, version, attempt, result, reason, created_at) VALUES (?, 2, 2, 'landed', '', ?)`, n, now())
	s.publish(t, events.Event{}, func(tx *sql.Tx) error {
		_, err := decisions.Create(context.Background(), tx, decisions.New{Kind: "conflict", ItemRef: fmt.Sprint(n), To: s.A.ID, Title: "Item conflicts with main"})
		return err
	})
	s.moveItem(t, n, "reviewing", "landing")
	a.WaitText("landing")
	a.WaitText("version 2 · gate passed · review passed")
	a.WaitText("attempt 2 · landed")
	a.WaitText("Item conflicts with main")
	for _, option := range decisions.OptionsOf("conflict") {
		a.WaitText(option)
	}

	// A notification naming the item reads it too.
	s.version(t, n, 3, "pending", "pending")
	s.publish(t, events.Event{}, func(tx *sql.Tx) error {
		return notify.Notify(context.Background(), tx, notify.Event{Type: notify.TypeItemDone, Title: "Item done", Link: fmt.Sprintf("/items/%d", n)}, []string{s.A.ID})
	})
	a.WaitText("version 3 · gate pending · review pending")

	// With the stream held off, nothing is read and nothing new shows.
	reads := len(sent(a, http.MethodGet, fmt.Sprintf("/api/v1/items/%d/versions", n)))
	servertest.RefuseStreams(1000)
	defer servertest.RefuseStreams(0)
	servertest.DropStreams()
	s.version(t, n, 4, "pending", "pending")
	s.moveItem(t, n, "landing", "verifying")
	time.Sleep(3 * time.Second)
	var text string
	a.Eval(`document.querySelector('.page').innerText`, &text)
	if strings.Contains(text, "version 4") {
		t.Error("a version added while the stream was held off showed")
	}
	if got := len(sent(a, http.MethodGet, fmt.Sprintf("/api/v1/items/%d/versions", n))); got != reads {
		t.Errorf("the view read the versions %d times while the stream was held off", got-reads)
	}
	servertest.RefuseStreams(0)

	// B has no decision of the item.
	b := s.browser(t, s.B.Key)
	b.Open(page)
	b.WaitText("version 1 · gate passed · review pending")
	b.WaitText("No decisions for you")
}

func TestLists(t *testing.T) {
	s := newShared(t)
	mine := s.CreateTask(t, s.A.Key, "polish the readme")
	theirs := s.CreateTask(t, s.B.Key, "fix the build")
	if r := s.Do(t, http.MethodPut, fmt.Sprintf("/api/v1/tasks/%d/grants/a", theirs), s.B.Key, map[string]any{"role": "watcher"}); r.Status != http.StatusOK {
		t.Fatalf("granting A: %d %s", r.Status, r.Body)
	}
	s.item(t, s.A.ID, "ready item", "ready")
	s.item(t, s.B.ID, "reviewing item", "reviewing")

	a := s.browser(t, s.A.Key)
	a.Open("/ui/tasks")
	a.WaitText("polish the readme")
	a.WaitText("Shared")
	a.WaitText("fix the build")
	waitSent(t, a, http.MethodGet, "/api/v1/tasks?shared=true")
	var filters []string
	a.Eval(`[...document.querySelectorAll('.page select')].map(e => e.name)`, &filters)
	if strings.Join(filters, ",") != "shared" {
		t.Errorf("the tasks list offers the filters %v, want shared", filters)
	}

	n := len(a.Requests())
	a.Open("/ui/tasks?shared=true")
	a.WaitText("fix the build")
	for _, r := range a.Requests()[n:] {
		if strings.HasSuffix(r.URL, "/api/v1/tasks") {
			t.Errorf("the shared list asked %s", r.URL)
		}
	}

	// A task created elsewhere appears.
	a.Open("/ui/tasks")
	a.WaitText("polish the readme")
	waitSent(t, a, http.MethodGet, "/api/v1/events")
	time.Sleep(300 * time.Millisecond)
	s.CreateTask(t, s.A.Key, "a task from the CLI")
	a.WaitText("a task from the CLI")

	a.Open("/ui/items?workspace=app&mine=true")
	waitSent(t, a, http.MethodGet, "/api/v1/items?workspace=app&mine=true")
	a.WaitText("ready item")
	a.Eval(`[...document.querySelectorAll('.page select')].map(e => e.name)`, &filters)
	if strings.Join(filters, ",") != "state,workspace,mine" {
		t.Errorf("the items list offers the filters %v, want state, workspace and mine", filters)
	}
	a.Open("/ui/items?state=ready")
	waitSent(t, a, http.MethodGet, "/api/v1/items?state=ready")
	a.WaitText("ready item")
	var text string
	a.Eval(`document.querySelector('.page').innerText`, &text)
	if strings.Contains(text, "reviewing item") {
		t.Error("the ready items list shows a reviewing item")
	}

	for _, r := range a.Requests() {
		path := strings.TrimPrefix(r.URL, a.Origin())
		if !strings.HasPrefix(path, "/api/v1/") || strings.HasPrefix(path, "/api/v1/auth/") {
			continue
		}
		if header(r, "Authorization") != "Bearer "+s.A.Key || strings.Contains(r.URL, s.A.Key) {
			t.Errorf("%s %s does not carry the key in its header alone", r.Method, path)
		}
	}
	_ = mine
}

// ask stores, in one transaction with its notification, the request or
// decision make creates, and returns its id. Asks are a few milliseconds
// apart, so that their order in the inbox is the order they were made.
func (s *shared) ask(t *testing.T, make func(ctx context.Context, tx *sql.Tx) (string, error)) string {
	t.Helper()
	time.Sleep(20 * time.Millisecond)
	var id string
	s.publish(t, events.Event{}, func(tx *sql.Tx) error {
		var err error
		id, err = make(context.Background(), tx)
		return err
	})
	return id
}

func (s *shared) request(t *testing.T, n int64, to, question string) string {
	t.Helper()
	return s.ask(t, func(ctx context.Context, tx *sql.Tx) (string, error) {
		a, err := asks.CreateRequest(ctx, tx, asks.RequestSpec{TaskNumber: n, Kind: asks.KindConfirm, Question: question, To: to, Source: asks.SourceRequest})
		return a.ID, err
	})
}

func (s *shared) decision(t *testing.T, n int64, kind, title string, options ...string) string {
	t.Helper()
	return s.ask(t, func(ctx context.Context, tx *sql.Tx) (string, error) {
		d, err := decisions.Create(ctx, tx, decisions.New{Kind: kind, TaskNumber: n, Title: title, Options: options})
		return d.ID, err
	})
}

// choose sets the select to the value as a person would, so that React
// sees the change.
func choose(t *testing.T, b *webtest.B, selector, value string) {
	t.Helper()
	// The options may come with a read still on its way.
	b.Until(fmt.Sprintf(`[...(document.querySelector(%q)?.options ?? [])].some(o => o.value === %q)`, selector, value))
	var ok bool
	b.Eval(fmt.Sprintf(`(() => {
		const s = document.querySelector(%q);
		if (!s) return false;
		Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, 'value').set.call(s, %q);
		s.dispatchEvent(new Event('change', {bubbles: true}));
		return s.value === %q;
	})()`, selector, value, value), &ok)
	if !ok {
		t.Fatalf("could not choose %s in %s", value, selector)
	}
}

// body is the JSON body of the request, as a map.
func body(t *testing.T, r webtest.Request) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.Body), &m); err != nil {
		t.Fatalf("%s %s: the body %q is not JSON: %v", r.Method, r.URL, r.Body, err)
	}
	return m
}

// gone waits until no element matches the selector.
func gone(b *webtest.B, selector string) {
	b.Until(fmt.Sprintf(`document.querySelector(%q) === null`, selector))
}

func TestInbox(t *testing.T) {
	s := newShared(t)
	n := s.CreateTask(t, s.A.Key, "plan the work")
	s.WaitState(t, n, "idle")
	plan := s.decision(t, n, "plan", "Approve the plan")
	ship := s.request(t, n, s.A.ID, "Ship it?")
	block := s.decision(t, n, "blocked", "The build is blocked")
	s.request(t, n, s.B.ID, "Is the staging host up?")
	mention, done := "mention-1", "done-1"
	s.exec(t, `INSERT INTO outpost_task_mentions (id, task_number, user_id, by_id, kind, excerpt, state, created_at) VALUES ('tm-1', ?, ?, ?, 'message', '@a have a look', 'delivered', ?)`, n, s.A.ID, s.B.ID, now())
	s.exec(t, `INSERT INTO outpost_mentions (id, user_id, task_mention_id, created_at) VALUES (?, ?, 'tm-1', ?)`, mention, s.A.ID, now())
	s.exec(t, `INSERT INTO outpost_done_entries (id, user_id, item_number, change, commit_sha, tokens, created_at) VALUES (?, ?, 7, NULL, ?, 1234, ?)`, done, s.A.ID, strings.Repeat("ab", 20), now())

	a := s.browser(t, s.A.Key)
	a.Open("/ui/inbox")
	a.WaitText("The build is blocked")
	var order []string
	a.Eval(`[...document.querySelectorAll('[data-section="needs-you"] [data-ask]')].map(e => e.dataset.ask)`, &order)
	if want := []string{plan, ship, block}; !slices.Equal(order, want) {
		t.Fatalf("the needs-you list is %v, want %v", order, want)
	}
	for id, options := range map[string][]string{plan: decisions.OptionsOf("plan"), ship: {"yes", "no"}, block: decisions.OptionsOf("blocked")} {
		var got []string
		a.Eval(fmt.Sprintf(`[...document.querySelectorAll('[data-ask=%q] [data-option]')].map(e => e.dataset.option)`, id), &got)
		if !slices.Equal(got, options) {
			t.Errorf("entry %s offers %v, want %v", id, got, options)
		}
	}
	var cards bool
	a.Eval(`[...document.querySelectorAll('[data-ask]')].every(e => e.dataset.slot === 'card')`, &cards)
	if !cards {
		t.Error("an entry is not a design-system Card")
	}
	var forms []string
	a.Eval(fmt.Sprintf(`[...document.querySelectorAll('[data-ask=%q] select[name=record] option')].map(e => e.value)`, plan), &forms)
	if !slices.Equal(forms, []string{"none", "adr", "steering", "decision"}) {
		t.Errorf("the record choices are %v, want none, adr, steering and decision", forms)
	}
	var waiting string
	a.Eval(`document.querySelector('[data-section="waiting-on"]').innerText`, &waiting)
	if !strings.Contains(waiting, "Is the staging host up?") || !strings.Contains(waiting, "b") {
		t.Errorf("Waiting on shows:\n%s", waiting)
	}

	// The request, answered yes, recorded as steering.
	choose(t, a, fmt.Sprintf(`[data-ask=%q] select[name=record]`, ship), "steering")
	a.ClickText(fmt.Sprintf(`[data-ask=%q] [data-option]`, ship), "yes")
	r := waitSent(t, a, http.MethodPost, "/api/v1/requests/"+ship+"/answer")
	if got := body(t, r); got["answer"] != "yes" || fmt.Sprint(got["record"]) != "map[form:steering]" {
		t.Errorf("the request's answer sent %s", r.Body)
	}
	gone(a, fmt.Sprintf(`[data-ask=%q]`, ship))

	// The decision, revised with a comment, recorded as a decision.
	a.Type(fmt.Sprintf(`[data-ask=%q] textarea[name=comment]`, plan), "split it in two")
	choose(t, a, fmt.Sprintf(`[data-ask=%q] select[name=record]`, plan), "decision")
	a.ClickText(fmt.Sprintf(`[data-ask=%q] [data-option]`, plan), "revise")
	r = waitSent(t, a, http.MethodPost, "/api/v1/decisions/"+plan+"/answer")
	if got := body(t, r); got["option"] != "revise" || got["comment"] != "split it in two" || fmt.Sprint(got["record"]) != "map[form:decision]" {
		t.Errorf("the decision's answer sent %s", r.Body)
	}
	gone(a, fmt.Sprintf(`[data-ask=%q]`, plan))

	// The record choice none sends no record.
	a.ClickText(fmt.Sprintf(`[data-ask=%q] [data-option]`, block), "revise")
	r = waitSent(t, a, http.MethodPost, "/api/v1/decisions/"+block+"/answer")
	if got := body(t, r); got["option"] != "revise" {
		t.Errorf("the second decision's answer sent %s", r.Body)
	} else if _, ok := got["record"]; ok {
		t.Errorf("the record choice none sent %s", r.Body)
	}

	// A mention and a done entry, dismissed.
	a.WaitText("@a have a look")
	a.ClickText(fmt.Sprintf(`[data-mention=%q] button`, mention), "Dismiss")
	waitSent(t, a, http.MethodDelete, "/api/v1/me/mentions/"+mention)
	gone(a, fmt.Sprintf(`[data-mention=%q]`, mention))
	a.ClickText(fmt.Sprintf(`[data-done=%q] button`, done), "Dismiss")
	waitSent(t, a, http.MethodDelete, "/api/v1/me/done/"+done)
	gone(a, fmt.Sprintf(`[data-done=%q]`, done))
}

func TestInbox_AnswerFails(t *testing.T) {
	s := newShared(t)
	n := s.CreateTask(t, s.A.Key, "ship the fix")
	s.WaitState(t, n, "idle")
	if r := s.Do(t, http.MethodPut, fmt.Sprintf("/api/v1/tasks/%d/grants/b", n), s.A.Key, map[string]any{"role": "driver"}); r.Status != http.StatusOK {
		t.Fatalf("granting B: %d %s", r.Status, r.Body)
	}
	id := s.decision(t, n, "plan", "Ship the fix?", "approve", "revise")

	a := s.browser(t, s.A.Key)
	a.Open("/ui/inbox")
	a.WaitText("Ship the fix?")
	if r := s.Do(t, http.MethodPost, "/api/v1/decisions/"+id+"/answer", s.B.Key, map[string]any{"option": "approve"}); r.Status != http.StatusOK {
		t.Fatalf("B answering: %d %s", r.Status, r.Body)
	}
	a.ClickText(fmt.Sprintf(`[data-ask=%q] [data-option]`, id), "approve")
	waitSent(t, a, http.MethodPost, "/api/v1/decisions/"+id+"/answer")
	entry := fmt.Sprintf(`[data-ask=%q]`, id)
	a.Until(fmt.Sprintf(`document.querySelector('%s [role=alert]')?.innerText.includes('decision already answered: approve by b')`, entry))
	var destructive bool
	a.Eval(fmt.Sprintf(`(() => { const e = document.querySelector('%s [role=alert]'); return e.dataset.slot === 'alert' && e.classList.contains('text-destructive') })()`, entry), &destructive)
	if !destructive {
		t.Error("the refusal is not in the destructive Alert")
	}
	time.Sleep(time.Second)
	var still bool
	a.Eval(fmt.Sprintf(`document.querySelector(%q) !== null`, entry), &still)
	if !still {
		t.Fatal("the refused entry left the list")
	}

	// The next inbox event removes it.
	s.request(t, n, s.A.ID, "Anything else?")
	a.WaitText("Anything else?")
	gone(a, entry)
}

// freePort answers a TCP port of the loopback interface that nothing
// listens on.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func TestDiff(t *testing.T) {
	s := newShared(t)
	n := s.CreateTask(t, s.A.Key, "tool printf 'one\\ntwo\\nthree\\n' > a.go")
	s.WaitState(t, n, "idle")

	a := s.browser(t, s.A.Key)
	a.Open(fmt.Sprintf("/ui/tasks/%d", n))
	a.ClickText("a", "Diff")
	a.Until(`location.pathname.endsWith('/diff')`)
	a.WaitText("a.go")
	a.WaitText("@@ -0,0 +1,3 @@")
	var numbers []string
	a.Eval(`[...document.querySelectorAll('[data-file="a.go"] button[data-line]')].map(e => e.dataset.line)`, &numbers)
	if !slices.Equal(numbers, []string{"1", "2", "3"}) {
		t.Fatalf("a.go's lines are numbered %v, want 1, 2 and 3 of the new file", numbers)
	}
	a.ClickText(`[data-file="a.go"] button[data-line="3"]`, "3")
	a.Type(`[data-file="a.go"] textarea[name=comment]`, "rename this")
	a.ClickText(`[data-file="a.go"] button`, "Comment")
	r := waitSent(t, a, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/comments", n))
	if got := body(t, r); got["path"] != "a.go" || got["line"] != float64(3) || got["text"] != "rename this" {
		t.Fatalf("the comment sent %s", r.Body)
	}
	a.Open(fmt.Sprintf("/ui/tasks/%d", n))
	a.WaitText("echo: Review comment on a.go:3: rename this")

	// A diff cut at 1 MiB, whose hunk starts at line 40 of b.go: the
	// snapshot an archived task keeps.
	m := s.CreateTask(t, s.A.Key, "start")
	s.WaitState(t, m, "idle")
	if r := s.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/archive", m), s.A.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("archiving: %d %s", r.Status, r.Body)
	}
	patch := "diff --git a/b.go b/b.go\nindex 1111111..2222222 100644\n--- a/b.go\n+++ b/b.go\n@@ -40,5 +40,6 @@ func B() {\n a\n-b\n+c\n d\n+e\n f\n g\n"
	snapshot, _ := json.Marshal(map[string]any{
		"base": "main", "merge_base": strings.Repeat("1", 40), "patch": patch, "truncated": true,
		"files": []map[string]any{{"path": "b.go", "status": "modified", "additions": 2, "deletions": 1}},
	})
	s.exec(t, `INSERT INTO outpost_task_diffs (task_number, diff, snapshot_at) VALUES (?, ?, ?)
		ON CONFLICT (task_number) DO UPDATE SET diff = excluded.diff, snapshot_at = excluded.snapshot_at`, m, string(snapshot), now())
	a.Open(fmt.Sprintf("/ui/tasks/%d/diff", m))
	a.WaitText("The diff is cut at 1 MiB")
	var d string
	a.Eval(`(() => { const row = [...document.querySelectorAll('[data-file="b.go"] [data-kind]')].find(e => e.dataset.kind === 'context' && e.innerText.trim().endsWith('d')); return row?.querySelector('button[data-line]')?.dataset.line ?? '' })()`, &d)
	if d != "42" {
		t.Fatalf("the line ' d' is numbered %q, want 42", d)
	}
	a.ClickText(`[data-file="b.go"] button[data-line="42"]`, "42")
	a.Type(`[data-file="b.go"] textarea[name=comment]`, "why d?")
	a.ClickText(`[data-file="b.go"] button`, "Comment")
	r = waitSent(t, a, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/comments", m))
	if got := body(t, r); got["path"] != "b.go" || got["line"] != float64(42) {
		t.Fatalf("the comment on ' d' sent %s", r.Body)
	}
}

// resizeFrame is a terminal's {resize: {cols, rows}} frame.
type resizeFrame struct {
	Resize *struct {
		Cols int `json:"cols"`
		Rows int `json:"rows"`
	} `json:"resize"`
}

// resizes are the resize frames the tab sent.
func resizes(b *webtest.B) []resizeFrame {
	var out []resizeFrame
	for _, f := range b.WSFramesSent() {
		var r resizeFrame
		if json.Unmarshal([]byte(f), &r) == nil && r.Resize != nil {
			out = append(out, r)
		}
	}
	return out
}

// resizedTo resizes the window and answers the last resize frame sent
// after it, with the rows the terminal renders.
func resizedTo(t *testing.T, b *webtest.B, width, height int64) (resizeFrame, int) {
	t.Helper()
	before := len(resizes(b))
	b.Resize(width, height)
	deadline := time.Now().Add(webtest.Wait)
	for len(resizes(b)) == before {
		if time.Now().After(deadline) {
			t.Fatalf("no resize frame after resizing to %dx%d", width, height)
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	all := resizes(b)
	var rows int
	b.Eval(`document.querySelectorAll('#terminal .xterm-rows > div').length`, &rows)
	return all[len(all)-1], rows
}

// pixels draws the CSS colours of the terminal's viewport and of the body
// onto a canvas and reads them back.
func pixels(b *webtest.B) (viewport, body [3]int) {
	var got [2][3]int
	b.Eval(`(() => {
		const c = document.createElement('canvas');
		c.width = c.height = 1;
		const x = c.getContext('2d', {willReadFrequently: true});
		const px = (css) => {
			x.clearRect(0, 0, 1, 1);
			x.fillStyle = '#000';
			x.fillStyle = css;
			x.fillRect(0, 0, 1, 1);
			return [...x.getImageData(0, 0, 1, 1).data].slice(0, 3);
		};
		return [
			px(getComputedStyle(document.querySelector('#terminal .xterm-viewport')).backgroundColor),
			px(getComputedStyle(document.body).backgroundColor),
		];
	})()`, &got)
	return got[0], got[1]
}

func near(a, b [3]int) bool {
	for i := range a {
		if d := a[i] - b[i]; d > 2 || d < -2 {
			return false
		}
	}
	return true
}

func TestPreviewAndTerminal(t *testing.T) {
	s := newShared(t)
	one, two := freePort(t), freePort(t)
	s.Repo.Commit(t, "main", map[string]string{".agents/services.yaml": fmt.Sprintf(
		"services:\n  - name: one\n    command: fakeweb %d\n    port: %d\n  - name: two\n    command: fakeweb %d\n    port: %d\n",
		one, one, two, two)}, "Declare the services")
	n := s.CreateTask(t, s.A.Key, "start")
	s.WaitState(t, n, "idle")

	a := s.browser(t, s.A.Key)
	a.Open(fmt.Sprintf("/ui/tasks/%d", n))
	a.WaitText("Previews")
	var listed []string
	a.Until(`document.querySelectorAll('[data-service]').length === 2`)
	a.Eval(`[...document.querySelectorAll('[data-service]')].map(e => e.dataset.service + ':' + e.dataset.port)`, &listed)
	if want := []string{fmt.Sprintf("one:%d", one), fmt.Sprintf("two:%d", two)}; !slices.Equal(listed, want) {
		t.Fatalf("the Previews panel lists %v, want %v", listed, want)
	}
	a.ClickText(`[data-service="two"] button`, "Open")
	if got := body(t, waitSent(t, a, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/previews", n))); got["port"] != float64(two) {
		t.Fatalf("Open on two asked for the port %v", got["port"])
	}
	tab := a.WaitTab(a.Origin() + "/p/")
	tab.WaitText("GET /")
	var where, storage string
	tab.Eval(`location.href`, &where)
	tab.Eval(`(() => { try { return 'read ' + localStorage.getItem('outpost.key') } catch (e) { return e.name } })()`, &storage)
	if storage != "SecurityError" {
		t.Errorf("the preview reading localStorage got %q, want a SecurityError", storage)
	}
	resp, err := http.Get(where)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("X-Fake-Web") != fmt.Sprint(two) {
		t.Errorf("the tab at %s answers the service on %q, want %d", where, resp.Header.Get("X-Fake-Web"), two)
	}
	if got := resp.Header.Values("Content-Security-Policy"); !slices.Equal(got, []string{"sandbox allow-scripts allow-forms allow-popups"}) {
		t.Errorf("the preview's Content-Security-Policy is %q", got)
	}

	// The terminal, in the first tab again: Chrome draws no frame in a tab
	// behind another.
	a.Front()
	a.ClickText("a", "Terminal")
	a.Until(`location.pathname.endsWith('/terminal')`)
	waitSent(t, a, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/terminal", n))
	a.Until(`document.querySelector('#terminal .xterm-rows') !== null`)
	deadline := time.Now().Add(60 * time.Second)
	for len(resizes(a)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the terminal never sent its size")
		}
		time.Sleep(100 * time.Millisecond)
	}
	a.Keys(`#terminal textarea`, "echo hi\n")
	a.Until(`[...document.querySelectorAll('#terminal .xterm-rows > div')].some(e => e.innerText.trim() === 'hi')`)

	wide, wideRows := resizedTo(t, a, 1000, 600)
	narrow, narrowRows := resizedTo(t, a, 700, 600)
	if wide.Resize.Rows != wideRows || narrow.Resize.Rows != narrowRows {
		t.Errorf("the frames' rows %d and %d, the rendered rows %d and %d", wide.Resize.Rows, narrow.Resize.Rows, wideRows, narrowRows)
	}
	if narrow.Resize.Cols >= wide.Resize.Cols || narrow.Resize.Rows != wide.Resize.Rows {
		t.Errorf("700 wide sent %+v after 1000 wide sent %+v", *narrow.Resize, *wide.Resize)
	}

	// The colours follow the theme.
	a.ColorScheme("dark")
	a.Until(`matchMedia('(prefers-color-scheme: dark)').matches`)
	time.Sleep(300 * time.Millisecond)
	darkTerm, darkBody := pixels(a)
	if !near(darkTerm, darkBody) {
		t.Errorf("dark: the terminal's background %v, the body's %v", darkTerm, darkBody)
	}
	a.ColorScheme("light")
	a.Until(`matchMedia('(prefers-color-scheme: light)').matches`)
	time.Sleep(300 * time.Millisecond)
	lightTerm, lightBody := pixels(a)
	if !near(lightTerm, lightBody) {
		t.Errorf("light: the terminal's background %v, the body's %v", lightTerm, lightBody)
	}
	if near(darkBody, lightBody) {
		t.Errorf("the body is %v in both schemes", darkBody)
	}
}

// fill sets the input to the value as a person typing it would, so that
// React sees the change.
func fill(t *testing.T, b *webtest.B, selector, value string) {
	t.Helper()
	var ok bool
	b.Eval(fmt.Sprintf(`(() => {
		const e = document.querySelector(%q);
		if (!e) return false;
		const proto = e instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
		Object.getOwnPropertyDescriptor(proto, 'value').set.call(e, %q);
		e.dispatchEvent(new Event('input', {bubbles: true}));
		return e.value === %q;
	})()`, selector, value, value), &ok)
	if !ok {
		t.Fatalf("could not fill %s with %q", selector, value)
	}
}

// count is the number of elements the selector matches.
func count(b *webtest.B, selector string) int {
	var n int
	b.Eval(fmt.Sprintf(`document.querySelectorAll(%q).length`, selector), &n)
	return n
}

// textOf is the text of the first element the selector matches.
func textOf(b *webtest.B, selector string) string {
	var s string
	b.Eval(fmt.Sprintf(`document.querySelector(%q)?.innerText ?? ''`, selector), &s)
	return s
}

func TestConfirm(t *testing.T) {
	s := newShared(t)
	bobID, bobKey := s.MakeAdmin(t, "bob")
	_ = bobID
	task := s.CreateTask(t, s.A.Key, "sleep 60")
	s.WaitState(t, task, "working")
	invite := s.CreateInvite(t, bobKey, "member")
	item := s.item(t, s.A.ID, "tidy the docs", "reviewing")
	var team struct {
		Members []struct{ ID, Username string } `json:"members"`
	}
	s.Do(t, http.MethodGet, "/api/v1/team", bobKey, nil).JSON(t, &team)
	var bName string
	for _, m := range team.Members {
		if m.ID == s.B.ID {
			bName = m.Username
		}
	}

	for _, c := range []struct {
		name, key, page, button, action, object, method, path string
	}{
		{"stop a task", s.A.Key, fmt.Sprintf("/ui/tasks/%d", task), "button", "Stop", fmt.Sprintf("task %d", task), http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/stop", task)},
		{"remove an agent account", s.A.Key, "/ui/settings", fmt.Sprintf(`[data-account=%q] button`, s.A.Account.ID), "Remove", "account " + s.A.Account.Name, http.MethodDelete, "/api/v1/me/accounts/" + s.A.Account.ID},
		{"revoke an invite", bobKey, "/ui/settings/team", fmt.Sprintf(`[data-invite=%q] button`, invite.ID), "Revoke", "invite", http.MethodDelete, "/api/v1/team/invites/" + invite.ID},
		{"remove a member", bobKey, "/ui/settings/team", fmt.Sprintf(`[data-member=%q] button`, s.B.ID), "Remove", bName, http.MethodDelete, "/api/v1/team/members/" + s.B.ID},
		{"discard an item", s.A.Key, fmt.Sprintf("/ui/items/%d", item), "button", "Discard", fmt.Sprintf("item %d", item), http.MethodPost, fmt.Sprintf("/api/v1/items/%d/abandon", item)},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := s.browser(t, c.key)
			b.Open(c.page)
			b.ClickText(c.button, c.action)
			b.Until(`document.querySelectorAll('[role=alertdialog]').length === 1`)
			if title := textOf(b, "[role=alertdialog] [data-slot=alert-dialog-title]"); !strings.Contains(title, c.action) || !strings.Contains(title, c.object) {
				t.Fatalf("the dialog asks %q, which does not name %s %s", title, c.action, c.object)
			}
			b.ClickText("[role=alertdialog] button", "Cancel")
			gone(b, "[role=alertdialog]")
			time.Sleep(500 * time.Millisecond)
			if got := sent(b, c.method, c.path); len(got) != 0 {
				t.Fatalf("Cancel sent %s %s", c.method, c.path)
			}
			b.ClickText(c.button, c.action)
			b.Until(`document.querySelectorAll('[role=alertdialog]').length === 1`)
			b.ClickText("[role=alertdialog] button", c.action)
			waitSent(t, b, c.method, c.path)
			b.Until(`document.querySelector('[data-sonner-toast]') !== null`)
			time.Sleep(500 * time.Millisecond)
			if got := sent(b, c.method, c.path); len(got) != 1 {
				t.Fatalf("confirming sent %s %s %d times", c.method, c.path, len(got))
			}
		})
	}
}

// saved submits the form of the field and answers the request it sent.
func saved(t *testing.T, b *webtest.B, field, button, method, path string) map[string]any {
	t.Helper()
	before := len(sent(b, method, path))
	b.ClickText(fmt.Sprintf(`[data-field=%q] button`, field), button)
	deadline := time.Now().Add(webtest.Wait)
	for {
		if rs := sent(b, method, path); len(rs) > before {
			r := rs[len(rs)-1]
			if r.Body == "" {
				return nil
			}
			return body(t, r)
		}
		if time.Now().After(deadline) {
			t.Fatalf("saving %s sent no %s %s", field, method, path)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestSettings(t *testing.T) {
	s := newShared(t)
	_, bobKey := s.MakeAdmin(t, "bob")
	ws := "/api/v1/workspaces/" + s.Workspace
	bob := s.browser(t, bobKey)
	bob.Open("/ui/settings/workspaces/" + s.Workspace)
	bob.WaitText("Allowed hosts")

	for _, c := range []struct {
		field, input, value string
		want                func(map[string]any) bool
	}{
		{"allowed_hosts", "allowed_hosts", "pypi.org", func(m map[string]any) bool { return fmt.Sprint(m["allowed_hosts"]) == "[pypi.org]" }},
		{"models.planner", "model", "opus", func(m map[string]any) bool { return fmt.Sprint(m["models"]) == "map[planner:map[model:opus]]" }},
		{"health_command", "health_command", "test -d .", func(m map[string]any) bool { return m["health_command"] == "test -d ." }},
		{"health_timeout_s", "health_timeout_s", "120", func(m map[string]any) bool { return m["health_timeout_s"] == float64(120) }},
		{"image", "image", "registry.test/outpost/app:2", func(m map[string]any) bool { return m["image"] == "registry.test/outpost/app:2" }},
	} {
		fill(t, bob, fmt.Sprintf(`[data-field=%q] input[name=%q]`, c.field, c.input), c.value)
		got := saved(t, bob, c.field, "Save", http.MethodPatch, ws)
		if !c.want(got) || len(got) != 1 {
			t.Errorf("saving %s sent %v", c.field, got)
		}
		bob.Until(fmt.Sprintf(`[...document.querySelectorAll('[data-sonner-toast]')].some(e => e.innerText.includes('Saved'))`))
	}
	if got := saved(t, bob, "paused", "Pause", http.MethodPatch, ws); got["paused"] != true || len(got) != 1 {
		t.Errorf("Pause sent %v", got)
	}
	bob.Until(`[...document.querySelectorAll('[data-field="paused"] button')].some(e => e.innerText.includes('Resume'))`)
	fill(t, bob, `[data-field="protected"] input[name=glob]`, "docs/**")
	choose(t, bob, `[data-field="protected"] select[name=approver]`, s.B.ID)
	if got := saved(t, bob, "protected", "Protect", http.MethodPost, ws+"/protected"); got["glob"] != "docs/**" || got["approver"] != s.B.ID {
		t.Errorf("protecting sent %v", got)
	}
	bob.Until(`document.querySelector('[data-rule="docs/**"]') !== null`)
	bob.Open("/ui/settings/workspaces/" + s.Workspace)
	bob.WaitText("Allowed hosts")
	for field, want := range map[string]string{
		`[data-field="allowed_hosts"] input[name=allowed_hosts]`:       "pypi.org",
		`[data-field="models.planner"] input[name=model]`:              "opus",
		`[data-field="health_command"] input[name=health_command]`:     "test -d .",
		`[data-field="health_timeout_s"] input[name=health_timeout_s]`: "120",
		`[data-field="image"] input[name=image]`:                       "registry.test/outpost/app:2",
	} {
		var got string
		bob.Eval(fmt.Sprintf(`document.querySelector(%q).value`, field), &got)
		if got != want {
			t.Errorf("after a reload %s reads %q, want %q", field, got, want)
		}
	}
	if !strings.Contains(textOf(bob, `[data-field="paused"]`), "Resume") {
		t.Error("after a reload the workspace no longer reads paused")
	}

	// The team.
	bob.Open("/ui/settings/team")
	bob.WaitText("Members")
	if got := saved(t, bob, "invite", "Create invite", http.MethodPost, "/api/v1/team/invites"); got["role"] != "member" {
		t.Errorf("creating an invite sent %v", got)
	}
	bob.Until(`document.querySelector('[data-field="invite"]').innerText.includes('/join/')`)
	choose(t, bob, fmt.Sprintf(`[data-member=%q] select[name=role]`, s.B.ID), "admin")
	r := waitSent(t, bob, http.MethodPatch, "/api/v1/team/members/"+s.B.ID)
	if got := body(t, r); got["role"] != "admin" {
		t.Errorf("changing B's role sent %v", got)
	}
	bob.Until(`[...document.querySelectorAll('[data-sonner-toast]')].some(e => e.innerText.includes('admin'))`)
	bob.Open("/ui/settings/team")
	bob.WaitText("Members")
	if strings.Contains(textOf(bob, ".page"), "/join/") {
		t.Error("the invite's link shows again after a reload")
	}

	// The audit log, with more entries than a page holds.
	for range 105 {
		s.CreateInvite(t, bobKey, "member")
	}
	bob.Open("/ui/settings/audit")
	bob.WaitText("Audit")
	fill(t, bob, `[data-field="audit"] input[name=action]`, "task.reassign")
	saved(t, bob, "audit", "Filter", http.MethodGet, "/api/v1/team/audit?action=task.reassign")
	fill(t, bob, `[data-field="audit"] input[name=action]`, "")
	choose(t, bob, `[data-field="audit"] select[name=actor]`, s.B.ID)
	fill(t, bob, `[data-field="audit"] input[name=since]`, "2026-01-01T00:00")
	fill(t, bob, `[data-field="audit"] input[name=until]`, "2099-01-01T00:00")
	before := len(sent(bob, http.MethodGet, "/api/v1/team/audit"))
	bob.ClickText(`[data-field="audit"] button`, "Filter")
	deadline := time.Now().Add(webtest.Wait)
	for len(sent(bob, http.MethodGet, "/api/v1/team/audit")) == before {
		if time.Now().After(deadline) {
			t.Fatal("filtering by actor and range sent nothing")
		}
		time.Sleep(50 * time.Millisecond)
	}
	all := sent(bob, http.MethodGet, "/api/v1/team/audit")
	q := queryOf(t, all[len(all)-1])
	if q.Get("actor") != s.B.ID || q.Has("action") || !rfc3339(q.Get("since")) || !rfc3339(q.Get("until")) {
		t.Errorf("filtering by actor and range asked %v", q)
	}
	// More: everything, then the page after the first.
	fill(t, bob, `[data-field="audit"] input[name=since]`, "")
	fill(t, bob, `[data-field="audit"] input[name=until]`, "")
	choose(t, bob, `[data-field="audit"] select[name=actor]`, "")
	saved(t, bob, "audit", "Filter", http.MethodGet, "/api/v1/team/audit")
	var first struct {
		Entries    []json.RawMessage `json:"entries"`
		NextBefore *int64            `json:"next_before"`
	}
	s.Do(t, http.MethodGet, "/api/v1/team/audit", bobKey, nil).JSON(t, &first)
	if first.NextBefore == nil {
		t.Fatal("the audit log fits one page")
	}
	// The list shows the first page before More asks for the next.
	bob.Until(fmt.Sprintf(`document.querySelectorAll('[data-entry]').length === %d`, len(first.Entries)))
	rows := len(first.Entries)
	bob.Eval(`(() => { const more = [...document.querySelectorAll('button')].find(b => b.innerText.includes('More')); more.click(); more.click(); return true })()`, nil)
	page := fmt.Sprintf("/api/v1/team/audit?before=%d", *first.NextBefore)
	waitSent(t, bob, http.MethodGet, page)
	bob.Until(fmt.Sprintf(`document.querySelectorAll('[data-entry]').length > %d`, rows))
	time.Sleep(500 * time.Millisecond)
	if n := len(sent(bob, http.MethodGet, page)); n != 1 {
		t.Errorf("More clicked twice asked for the next page %d times", n)
	}
	var ids []string
	bob.Eval(`[...document.querySelectorAll('[data-entry]')].map(e => e.dataset.entry)`, &ids)
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Fatalf("the audit log shows entry %s twice", id)
		}
		seen[id] = true
	}

	// The account: an agent account, a secret, the brief.
	a := s.browser(t, s.A.Key)
	a.Open("/ui/settings")
	a.WaitText("Agent accounts")
	choose(t, a, `[data-field="account"] select[name=agent]`, "codex")
	choose(t, a, `[data-field="account"] select[name=kind]`, "api_key")
	fill(t, a, `[data-field="account"] input[name=name]`, "spare")
	fill(t, a, `[data-field="account"] input[name=credential]`, "sk-spare")
	if got := saved(t, a, "account", "Connect", http.MethodPost, "/api/v1/me/accounts"); got["agent"] != "codex" || got["kind"] != "api_key" || got["name"] != "spare" || got["credential"] != "sk-spare" {
		t.Errorf("connecting an account sent %v", got)
	}
	a.Until(`[...document.querySelectorAll('[data-account]')].some(e => e.innerText.includes('spare'))`)
	fill(t, a, `[data-field="secret"] input[name=name]`, "MY_TOKEN")
	fill(t, a, `[data-field="secret"] input[name=value]`, "s3cret")
	if got := saved(t, a, "secret", "Set", http.MethodPut, "/api/v1/me/secrets/MY_TOKEN"); got["value"] != "s3cret" {
		t.Errorf("setting a secret sent %v", got)
	}
	a.Until(`document.querySelector('[data-secret="MY_TOKEN"]') !== null`)
	if strings.Contains(textOf(a, ".page"), "s3cret") || strings.Contains(textOf(a, ".page"), "sk-spare") {
		t.Error("the page shows a credential or a secret's value")
	}
	a.ClickText(fmt.Sprintf(`[data-account=%q] button`, s.A.Account.ID), "Remove")
	a.ClickText("[role=alertdialog] button", "Remove")
	waitSent(t, a, http.MethodDelete, "/api/v1/me/accounts/"+s.A.Account.ID)
	gone(a, fmt.Sprintf(`[data-account=%q]`, s.A.Account.ID))
	fill(t, a, `[data-field="brief"] input[name=time]`, "08:30")
	fill(t, a, `[data-field="brief"] input[name=tz]`, "Europe/Berlin")
	if got := saved(t, a, "brief", "Save", http.MethodPatch, "/api/v1/me/brief"); got["time"] != "08:30" || got["tz"] != "Europe/Berlin" {
		t.Errorf("setting the brief sent %v", got)
	}
	a.Until(`[...document.querySelectorAll('[data-sonner-toast]')].some(e => e.innerText.includes('Saved'))`)

	// A member reads the workspace's settings and sees no audit or roles.
	a.Open("/ui/settings/workspaces/" + s.Workspace)
	a.WaitText("pypi.org")
	if n := count(a, ".page input, .page select, .page textarea, .page form button"); n != 0 {
		t.Errorf("a member's workspace settings hold %d controls", n)
	}
	a.Open("/ui/settings/team")
	a.WaitText("Members")
	if n := count(a, "select[name=role]"); n != 0 {
		t.Errorf("a member's team page holds %d role controls", n)
	}
	a.Open("/ui/settings")
	a.WaitText("Agent accounts")
	if strings.Contains(textOf(a, ".page"), "Audit") {
		t.Error("a member's settings offer the audit log")
	}
}

func queryOf(t *testing.T, r webtest.Request) url.Values {
	t.Helper()
	u, err := url.Parse(r.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

func rfc3339(s string) bool {
	_, err := time.Parse(time.RFC3339, s)
	return err == nil
}

func TestSettings_Errors(t *testing.T) {
	s := newShared(t)
	_, bobKey := s.MakeAdmin(t, "bob")
	ws := "/api/v1/workspaces/" + s.Workspace
	bob := s.browser(t, bobKey)
	page := "/ui/settings/workspaces/" + s.Workspace

	bob.Open(page)
	bob.WaitText("Allowed hosts")
	hosts := `[data-field="allowed_hosts"] input[name=allowed_hosts]`
	fill(t, bob, hosts, "bad host")
	if got := saved(t, bob, "allowed_hosts", "Save", http.MethodPatch, ws); len(got) != 1 {
		t.Errorf("saving the allowed hosts sent %v", got)
	}
	bob.Until(`document.querySelector('[data-field="allowed_hosts"] .notice')?.innerText.includes('allowed host bad host must be a host name or *.domain')`)
	var invalid, kept string
	bob.Eval(fmt.Sprintf(`document.querySelector(%q).getAttribute('aria-invalid')`, hosts), &invalid)
	bob.Eval(fmt.Sprintf(`document.querySelector(%q).value`, hosts), &kept)
	if invalid != "true" || kept != "bad host" {
		t.Errorf("after the refusal the field has aria-invalid %q and the value %q", invalid, kept)
	}
	if n := count(bob, ".notice"); n != 1 {
		t.Errorf("%d messages show, want the allowed hosts' alone", n)
	}

	bob.Open(page)
	bob.WaitText("Allowed hosts")
	timeout := `[data-field="health_timeout_s"] input[name=health_timeout_s]`
	fill(t, bob, timeout, "0")
	if got := saved(t, bob, "health_timeout_s", "Save", http.MethodPatch, ws); len(got) != 1 || got["health_timeout_s"] != float64(0) {
		t.Errorf("saving the health timeout sent %v", got)
	}
	bob.Until(`document.querySelector('[data-field="health_timeout_s"] .notice')?.innerText.includes('health_timeout_s must be 1 to 3600')`)
	if n := count(bob, `[data-field="allowed_hosts"] .notice`); n != 0 {
		t.Error("a message shows under the allowed hosts")
	}
	bob.Eval(fmt.Sprintf(`document.querySelector(%q).value`, timeout), &kept)
	if kept != "0" {
		t.Errorf("the health timeout reads %q after the refusal, want 0", kept)
	}
}

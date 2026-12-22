package web_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil"
	"github.com/agent-fox-dev/outpost/internal/web/webtest"
)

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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

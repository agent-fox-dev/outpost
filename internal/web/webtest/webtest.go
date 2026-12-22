// Package webtest drives Outpost's web UI in headless Chrome or Chromium for
// tests, recording the requests the page sends. A test whose machine has
// neither browser is skipped.
package webtest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

// Wait is how long an action waits for the page before the test fails.
const Wait = 10 * time.Second

// Request is one request the page sent.
type Request struct {
	Method  string
	URL     string
	Headers map[string]string
	Body    string
	// At is when the browser reported the request.
	At time.Time
}

// B is one browser tab open on the server at origin.
type B struct {
	t      testing.TB
	ctx    context.Context
	origin string

	mu       sync.Mutex
	requests []Request
	frames   []string
}

// browsers are the executables tried, in order, after $CHROME_PATH.
var browsers = []string{
	"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
	"/Applications/Chromium.app/Contents/MacOS/Chromium",
	"headless_shell", "headless-shell", "chromium", "chromium-browser",
	"google-chrome", "google-chrome-stable", "chrome",
}

// execPath is the browser to start, or "" when the machine has none.
func execPath() string {
	if p := os.Getenv("CHROME_PATH"); p != "" {
		return p
	}
	for _, name := range browsers {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

// Browser starts a headless browser with a tab on the server at origin
// (http://127.0.0.1:<port>), closed when the test ends. It skips the test
// when neither Chrome nor Chromium is installed.
func Browser(t testing.TB, origin string) *B {
	t.Helper()
	path := execPath()
	if path == "" {
		t.Skip("neither Chrome nor Chromium is installed")
	}
	opts := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
	opts = append(opts, chromedp.ExecPath(path), chromedp.WindowSize(1280, 900))
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(), opts...)
	ctx, cancel := chromedp.NewContext(allocCtx)
	t.Cleanup(func() {
		cancel()
		cancelAlloc()
	})
	b := &B{t: t, ctx: ctx, origin: strings.TrimSuffix(origin, "/")}
	b.listen(ctx)
	if err := chromedp.Do(ctx, chromedp.Navigate("about:blank")); err != nil {
		t.Fatalf("starting the browser: %v", err)
	}
	return b
}

// listen records the requests and WebSocket frames of the tab of ctx.
func (b *B) listen(ctx context.Context) {
	b.t.Helper()
	err := chromedp.Listen(ctx, func(ev any) {
		switch ev := ev.(type) {
		case *network.EventRequestWillBeSent:
			r := Request{Method: ev.Request.Method, URL: ev.Request.URL, Headers: map[string]string{}, At: time.Now()}
			for k, v := range ev.Request.Headers {
				r.Headers[k] = fmt.Sprint(v)
			}
			for _, e := range ev.Request.PostDataEntries {
				r.Body += string(e.Bytes)
			}
			b.mu.Lock()
			b.requests = append(b.requests, r)
			b.mu.Unlock()
		case *network.EventWebSocketFrameSent:
			if ev.Response != nil {
				b.mu.Lock()
				b.frames = append(b.frames, string(ev.Response.PayloadData))
				b.mu.Unlock()
			}
		}
	})
	if err != nil {
		b.t.Fatalf("listening to the browser: %v", err)
	}
}

// Context is the tab's chromedp context, for what B does not offer.
func (b *B) Context() context.Context { return b.ctx }

// Origin is the server's address the tab opens paths on.
func (b *B) Origin() string { return b.origin }

func (b *B) do(what string, steps ...chromedp.Action[chromedp.Void]) {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(b.ctx, Wait)
	defer cancel()
	if err := chromedp.Do(ctx, steps...); err != nil {
		b.t.Fatalf("%s: %v", what, err)
	}
}

// SignIn signs the tab in with the API key, as the sign-in page does: it
// keeps the key in the origin's localStorage.
func (b *B) SignIn(key string) {
	b.t.Helper()
	b.do("signing in", chromedp.Navigate(b.origin+"/healthz"))
	b.Eval(fmt.Sprintf("localStorage.setItem('outpost.key', %s)", quote(key)), nil)
}

// Open opens the path (with its query) on the server and waits for the load.
func (b *B) Open(path string) {
	b.t.Helper()
	b.do("opening "+path, chromedp.Navigate(b.origin+path))
}

// Click clicks the first element the CSS selector matches, once it is visible.
func (b *B) Click(selector string) {
	b.t.Helper()
	b.do("clicking "+selector, chromedp.Click(chromedp.CSS(selector)))
}

// Type types the text into the element the CSS selector matches.
func (b *B) Type(selector, text string) {
	b.t.Helper()
	b.do("typing into "+selector, chromedp.SendKeys(chromedp.CSS(selector), text))
}

// WaitText waits until the page's text holds text.
func (b *B) WaitText(text string) {
	b.t.Helper()
	deadline := time.Now().Add(Wait)
	for {
		var body string
		b.Eval("document.body ? document.body.innerText : ''", &body)
		if strings.Contains(body, text) {
			return
		}
		if time.Now().After(deadline) {
			b.t.Fatalf("the page never showed %q; it shows:\n%s", text, body)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Until waits until the expression, evaluated in the page, is true.
func (b *B) Until(js string) {
	b.t.Helper()
	deadline := time.Now().Add(Wait)
	for {
		var ok bool
		b.Eval("!!("+js+")", &ok)
		if ok {
			return
		}
		if time.Now().After(deadline) {
			var url string
			b.Eval("location.href", &url)
			b.t.Fatalf("on %s, %s never held", url, js)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// ClickText clicks, with the mouse, the first visible element the CSS
// selector matches whose text holds text, scrolled into view first, once
// it is what the mouse would hit there (no overlay, such as a closing
// dialog's, covers it).
func (b *B) ClickText(selector, text string) {
	b.t.Helper()
	find := fmt.Sprintf(`[...document.querySelectorAll(%s)].find(e => e.innerText.includes(%s) && e.getClientRects().length > 0)`, quote(selector), quote(text))
	at := fmt.Sprintf(`(() => {
		const e = %s;
		if (!e) return null;
		e.scrollIntoView({block: 'center', inline: 'center'});
		const r = e.getBoundingClientRect();
		const x = r.x + r.width / 2, y = r.y + r.height / 2;
		const hit = document.elementFromPoint(x, y);
		return hit && (hit === e || e.contains(hit)) ? {X: x, Y: y} : null;
	})()`, find)
	b.Until(at)
	var p struct{ X, Y float64 }
	b.Eval(at, &p)
	b.do(fmt.Sprintf("clicking %s %q", selector, text), chromedp.MouseClickXY(p.X, p.Y))
}

// Eval evaluates the expression in the page, awaiting a promise, and decodes
// its value into out (none when out is nil).
func (b *B) Eval(js string, out any) {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(b.ctx, Wait)
	defer cancel()
	v, err := chromedp.Run(ctx, chromedp.Evaluate[json.RawMessage](js, chromedp.EvalAwaitPromise, chromedp.EvalIgnoreExceptions))
	if err != nil && !strings.Contains(err.Error(), "undefined") {
		b.t.Fatalf("evaluating %s: %v", js, err)
	}
	if out != nil && v != nil {
		if err := json.Unmarshal(v, out); err != nil {
			b.t.Fatalf("decoding %s: %v", js, err)
		}
	}
}

// OnNewDocument runs the script in every document the tab loads from now
// on, before the page's own scripts.
func (b *B) OnNewDocument(js string) {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(b.ctx, Wait)
	defer cancel()
	if _, err := chromedp.Call(ctx, page.AddScriptToEvaluateOnNewDocument, page.AddScriptToEvaluateOnNewDocumentParams{Source: js}); err != nil {
		b.t.Fatalf("adding a script: %v", err)
	}
}

// Requests are the requests the tab sent so far, in order.
func (b *B) Requests() []Request {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Request(nil), b.requests...)
}

// WSFramesSent are the payloads of the WebSocket frames the tab sent so far.
func (b *B) WSFramesSent() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.frames...)
}

// Resize sets the bounds of the tab's window.
func (b *B) Resize(width, height int64) {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(b.ctx, Wait)
	defer cancel()
	tid := chromedp.FromContext(b.ctx).Target.TargetID
	w, err := chromedp.CallBrowser(ctx, browser.GetWindowForTarget, browser.GetWindowForTargetParams{TargetID: tid})
	if err != nil {
		b.t.Fatalf("finding the window: %v", err)
	}
	normal := browser.WindowStateNormal
	if _, err := chromedp.CallBrowser(ctx, browser.SetWindowBounds, browser.SetWindowBoundsParams{
		WindowID: w.WindowID, Bounds: &browser.Bounds{WindowState: normal},
	}); err != nil {
		b.t.Fatalf("restoring the window: %v", err)
	}
	if _, err := chromedp.CallBrowser(ctx, browser.SetWindowBounds, browser.SetWindowBoundsParams{
		WindowID: w.WindowID, Bounds: &browser.Bounds{Width: width, Height: height},
	}); err != nil {
		b.t.Fatalf("resizing the window: %v", err)
	}
}

// WaitTab waits for a new tab whose URL starts with urlPrefix and returns it.
func (b *B) WaitTab(urlPrefix string) *B {
	b.t.Helper()
	deadline := time.Now().Add(Wait)
	for {
		infos, err := chromedp.Targets(b.ctx)
		if err != nil {
			b.t.Fatalf("listing the tabs: %v", err)
		}
		for _, info := range infos {
			if info.Type == "page" && strings.HasPrefix(info.URL, urlPrefix) {
				return b.attach(info.TargetID)
			}
		}
		if time.Now().After(deadline) {
			b.t.Fatalf("no tab opened on %s", urlPrefix)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (b *B) attach(id target.ID) *B {
	ctx, cancel := chromedp.NewContext(b.ctx, chromedp.WithTargetID(id))
	b.t.Cleanup(cancel)
	tab := &B{t: b.t, ctx: ctx, origin: b.origin}
	tab.listen(ctx)
	return tab
}

// Keys types the text into the element the CSS selector matches as a
// keyboard does for a terminal: the text inserted as typed input, each
// "\n" a press of Enter. Type's events (a keyDown and a separate char per
// key) reach a terminal emulator, which reads both, twice.
func (b *B) Keys(selector, text string) {
	b.t.Helper()
	b.do("focusing "+selector, chromedp.Focus(chromedp.CSS(selector)))
	ctx, cancel := context.WithTimeout(b.ctx, Wait)
	defer cancel()
	for i, part := range strings.Split(text, "\n") {
		if i > 0 {
			for _, typ := range []input.DispatchKeyEventType{input.DispatchKeyEventTypeRawKeyDown, input.DispatchKeyEventTypeKeyUp} {
				if _, err := chromedp.Call(ctx, input.DispatchKeyEvent, input.DispatchKeyEventParams{
					Type: typ, Key: "Enter", Code: "Enter", WindowsVirtualKeyCode: 13, NativeVirtualKeyCode: 13,
				}); err != nil {
					b.t.Fatalf("pressing Enter in %s: %v", selector, err)
				}
			}
		}
		if part == "" {
			continue
		}
		if _, err := chromedp.Call(ctx, input.InsertText, input.InsertTextParams{Text: part}); err != nil {
			b.t.Fatalf("typing into %s: %v", selector, err)
		}
	}
}

// Front brings the tab to the front, as a person switching back to it
// does: Chrome runs no animation frame in a tab behind another.
func (b *B) Front() {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(b.ctx, Wait)
	defer cancel()
	if _, err := chromedp.Call(ctx, page.BringToFront, cdp.Empty{}); err != nil {
		b.t.Fatalf("bringing the tab to the front: %v", err)
	}
}

// ColorScheme makes the tab prefer the colour scheme, light or dark.
func (b *B) ColorScheme(scheme string) {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(b.ctx, Wait)
	defer cancel()
	if _, err := chromedp.Call(ctx, emulation.SetEmulatedMedia, emulation.SetEmulatedMediaParams{
		Features: []*emulation.MediaFeature{{Name: "prefers-color-scheme", Value: scheme}},
	}); err != nil {
		b.t.Fatalf("emulating %s: %v", scheme, err)
	}
}

func quote(s string) string {
	q, _ := json.Marshal(s)
	return string(q)
}

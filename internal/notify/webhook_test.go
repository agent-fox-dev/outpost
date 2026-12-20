package notify_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/decisions"
)

// hooked gives A a webhook of the types at the url and answers its secret.
func (f *fixture) hooked(t *testing.T, url string, types ...string) string {
	t.Helper()
	v := f.settings(t, f.A.Key, map[string]any{"webhook": map[string]any{"url": url, "types": types}})
	return v["webhook"].(map[string]any)["secret"].(string)
}

// deliveryState is the state of the only webhook delivery.
func (f *fixture) deliveryState(t testing.TB) string {
	t.Helper()
	var s string
	_ = f.DB().SqlDB.QueryRow(`SELECT state FROM outpost_deliveries WHERE target = 'webhook'`).Scan(&s)
	return s
}

func TestWebhook_Delivers(t *testing.T) {
	t.Parallel()
	t.Run("at once", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		rc := newReceiver(t, f.clock)
		secret := f.hooked(t, rc.URL, "decision")
		d := f.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Go"})
		start := time.Now()
		eventually(t, "the POST", func() bool { return len(rc.got()) == 1 })
		if time.Since(start) > time.Second {
			t.Fatalf("the POST came after %v", time.Since(start))
		}
		p := rc.got()[0]
		var body map[string]any
		if err := json.Unmarshal(p.Body, &body); err != nil {
			t.Fatal(err)
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(p.Body)
		if p.ContentType != "application/json" || p.Signature != "sha256="+hex.EncodeToString(mac.Sum(nil)) ||
			body["type"] != "decision" || body["title"] != "Decision: Go" || body["body"] != "" ||
			body["link"] != "/decisions/"+d.ID || body["id"] == nil || body["created_at"] == nil || len(body) != 6 {
			t.Fatalf("the POST: %+v %s", p, p.Body)
		}
		eventually(t, "delivered", func() bool { return f.deliveryState(t) == "delivered" })
	})
	for _, tc := range []struct {
		name  string
		delay time.Duration
		code  int
		first string // the state after the first attempt
	}{
		{"200 after 9 s", 9 * time.Second, 200, "delivered"},
		{"204", 0, 204, "delivered"},
		{"200 after 11 s", 11 * time.Second, 200, "pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			rc := newReceiver(t, f.clock)
			rc.answer = func(n int, w http.ResponseWriter) {
				if n == 1 {
					time.Sleep(tc.delay)
				}
				w.WriteHeader(tc.code)
			}
			f.hooked(t, rc.URL, "decision")
			f.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Slow"})
			eventually(t, "the first attempt's end", func() bool {
				var attempts int
				_ = f.DB().SqlDB.QueryRow(`SELECT attempts FROM outpost_deliveries WHERE target = 'webhook'`).Scan(&attempts)
				return f.deliveryState(t) == "delivered" || attempts == 1
			})
			if got := f.deliveryState(t); got != tc.first {
				t.Fatalf("after the first attempt the delivery is %s, want %s", got, tc.first)
			}
			if tc.first == "pending" {
				f.clock.Advance(time.Minute)
				eventually(t, "the retry", func() bool { return f.deliveryState(t) == "delivered" })
				if n := len(rc.got()); n != 2 {
					t.Fatalf("%d attempts, want 2", n)
				}
			}
		})
	}
}

// attemptsAt checks the attempts the receiver got as the clock advances:
// at t, t+1m, t+4m and t+10m, none in between, then failed and the log
// line with the reason.
func (f *fixture) attemptsAt(t *testing.T, count func() int, logLine string) {
	t.Helper()
	eventually(t, "the first attempt", func() bool { return count() == 1 })
	for i, wait := range []time.Duration{time.Minute, 3 * time.Minute, 6 * time.Minute} {
		f.clock.Advance(wait - time.Second)
		time.Sleep(300 * time.Millisecond)
		if n := count(); n != i+1 {
			t.Fatalf("%d attempts a second before the retry %d, want %d", n, i+1, i+1)
		}
		f.clock.Advance(time.Second)
		eventually(t, "the next attempt", func() bool { return count() == i+2 })
	}
	eventually(t, "the log line", func() bool { return strings.Contains(f.log.String(), logLine) })
	f.clock.Advance(time.Hour)
	time.Sleep(300 * time.Millisecond)
	if n := count(); n != 4 {
		t.Fatalf("%d attempts after the last, want 4", n)
	}
}

func TestWebhook_Retries(t *testing.T) {
	t.Parallel()
	notificationID := func(f *fixture) string {
		var id string
		_ = f.DB().SqlDB.QueryRow(`SELECT notification_id FROM outpost_deliveries WHERE target = 'webhook'`).Scan(&id)
		return id
	}
	for _, code := range []int{500, 404} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			rc := newReceiver(t, f.clock)
			rc.answer = func(_ int, w http.ResponseWriter) { w.WriteHeader(code) }
			f.hooked(t, rc.URL, "decision")
			f.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Fails"})
			var id string
			eventually(t, "the delivery", func() bool { id = notificationID(f); return id != "" })
			f.attemptsAt(t, func() int { return len(rc.got()) }, "notification "+id+" to "+rc.URL+" failed: status "+itoa(code))
			if got := f.deliveryState(t); got != "failed" {
				t.Fatalf("the delivery is %s, want failed", got)
			}
		})
	}
	t.Run("500 then 200", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		rc := newReceiver(t, f.clock)
		rc.answer = func(n int, w http.ResponseWriter) {
			if n == 1 {
				w.WriteHeader(500)
				return
			}
			w.WriteHeader(200)
		}
		f.hooked(t, rc.URL, "decision")
		start := f.clock.Now()
		f.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Then works"})
		eventually(t, "the first attempt", func() bool { return len(rc.got()) == 1 })
		f.clock.Advance(time.Minute)
		eventually(t, "delivered", func() bool { return f.deliveryState(t) == "delivered" })
		f.clock.Advance(time.Hour)
		time.Sleep(300 * time.Millisecond)
		if got := rc.got(); len(got) != 2 || !got[1].At.Equal(start.Add(time.Minute)) {
			t.Fatalf("attempts %+v, want two, the second at t+1m", got)
		}
	})
	t.Run("connection refused", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		url := "http://" + l.Addr().String() + "/hook"
		l.Close()
		f.hooked(t, url, "decision")
		f.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Nobody"})
		var id string
		eventually(t, "the delivery", func() bool { id = notificationID(f); return id != "" })
		attempts := func() int {
			var n int
			_ = f.DB().SqlDB.QueryRow(`SELECT attempts FROM outpost_deliveries WHERE target = 'webhook'`).Scan(&n)
			return n
		}
		f.attemptsAt(t, attempts, "notification "+id+" to "+url+" failed: ")
		if !strings.Contains(f.log.String(), "connection refused") {
			t.Fatalf("the log lacks the connection error:\n%s", f.log.String())
		}
	})
	t.Run("never answers", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		release := make(chan struct{})
		rc := newReceiver(t, f.clock)
		// Registered after the receiver's Close, so it runs first.
		t.Cleanup(func() { close(release) })
		rc.answer = func(_ int, w http.ResponseWriter) { <-release }
		f.hooked(t, rc.URL, "request")
		start := time.Now()
		if r := f.Do(t, http.MethodPost, "/api/v1/tasks/1/requests", f.tok, map[string]any{"kind": "question", "question": "Blocked?"}); r.Status != 201 {
			t.Fatalf("asking: status %d", r.Status)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("the request answered after %v", time.Since(start))
		}
		eventually(t, "the attempt", func() bool { return len(rc.got()) == 1 })
		began := time.Now()
		eventually(t, "the timeout", func() bool {
			return f.count(t, `SELECT attempts FROM outpost_deliveries WHERE target = 'webhook'`) == 1
		})
		if took := time.Since(began); took < 9*time.Second || took > 12*time.Second {
			t.Fatalf("the attempt failed after %v, want 10 s", took)
		}
		var lastError string
		_ = f.DB().SqlDB.QueryRow(`SELECT last_error FROM outpost_deliveries WHERE target = 'webhook'`).Scan(&lastError)
		if lastError != "timed out after 10s" || f.deliveryState(t) != "pending" {
			t.Fatalf("after the timeout: %s, %q", f.deliveryState(t), lastError)
		}
	})
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

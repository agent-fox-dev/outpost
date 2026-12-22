package notify_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"
	"sync"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/decisions"
)

var types = []string{"request", "decision", "answer", "workspace_red", "workspace_held", "checkin_failed", "mention", "item_done", "rule_failed", "brief"}

func TestSettings(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	get := func() map[string]any {
		t.Helper()
		r := f.Do(t, http.MethodGet, "/api/v1/me/notifications", f.A.Key, nil)
		if r.Status != http.StatusOK {
			t.Fatalf("GET: status %d", r.Status)
		}
		var v map[string]any
		r.JSON(t, &v)
		return v
	}
	allTrue := map[string]any{}
	for _, ty := range types {
		allTrue[ty] = true
	}
	if v := get(); fmt.Sprint(v["browser"]) != fmt.Sprint(allTrue) || v["webhook"] != nil {
		t.Fatalf("the defaults are %v", v)
	}
	hex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)
	webhookOf := func(v map[string]any) map[string]any {
		w, _ := v["webhook"].(map[string]any)
		return w
	}

	v := f.settings(t, f.A.Key, map[string]any{"webhook": map[string]any{"url": "https://h.example/x", "types": []string{"decision", "workspace_red"}}})
	w := webhookOf(v)
	first, _ := w["secret"].(string)
	if w["url"] != "https://h.example/x" || fmt.Sprint(w["types"]) != "[decision workspace_red]" || !hex64.MatchString(first) {
		t.Fatalf("setting a webhook answered %v", v)
	}
	if w := webhookOf(get()); w["secret"] != nil || w["url"] != "https://h.example/x" {
		t.Fatalf("GET after it answered %v", w)
	}
	v = f.settings(t, f.A.Key, map[string]any{"browser": map[string]any{"decision": false}})
	b := v["browser"].(map[string]any)
	for _, ty := range types {
		if b[ty] != (ty != "decision") {
			t.Fatalf("after turning decisions off the browser settings are %v", b)
		}
	}

	for _, tc := range []struct {
		body any
		msg  string
	}{
		{map[string]any{"webhook": map[string]any{"url": "ftp://x"}}, "webhook url must be http or https"},
		{map[string]any{"webhook": map[string]any{"types": []string{"party"}, "url": "ftp://x"}}, "unknown notification type party"},
		{map[string]any{"browser": map[string]any{"party": true}}, "unknown notification type party"},
	} {
		if r := f.Do(t, http.MethodPatch, "/api/v1/me/notifications", f.A.Key, tc.body); r.Status != 400 || r.ErrorMessage() != tc.msg {
			t.Fatalf("PATCH %v: status %d %q, want 400 %q", tc.body, r.Status, r.ErrorMessage(), tc.msg)
		}
	}

	// Types alone keep the url and the secret; so does the same url.
	sealed := func() string {
		var s []byte
		if err := f.DB().SqlDB.QueryRow(`SELECT webhook_secret FROM outpost_notify_settings WHERE user_id = ?`, f.A.ID).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return string(s)
	}
	stored := sealed()
	v = f.settings(t, f.A.Key, map[string]any{"webhook": map[string]any{"types": []string{"request"}}})
	if w := webhookOf(v); w["url"] != "https://h.example/x" || fmt.Sprint(w["types"]) != "[request]" || w["secret"] != nil {
		t.Fatalf("changing the types answered %v", v)
	}
	if w := webhookOf(f.settings(t, f.A.Key, map[string]any{"webhook": map[string]any{"url": "https://h.example/x"}})); w["secret"] != nil {
		t.Fatalf("the same url answered a secret: %v", w)
	}
	if sealed() != stored {
		t.Fatal("changing the types or giving the same url changed the stored secret")
	}

	// A new url answers a new secret, which signs the deliveries.
	rc := newReceiver(t, f.clock)
	v = f.settings(t, f.A.Key, map[string]any{"webhook": map[string]any{"url": rc.URL, "types": []string{"decision"}}})
	second, _ := webhookOf(v)["secret"].(string)
	if !hex64.MatchString(second) || second == first {
		t.Fatalf("a new url answered the secret %q, the first was %q", second, first)
	}
	f.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Signed"})
	eventually(t, "the signed delivery", func() bool { return len(rc.got()) == 1 })
	p := rc.got()[0]
	mac := hmac.New(sha256.New, []byte(second))
	mac.Write(p.Body)
	if p.Signature != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("the delivery's signature %q does not verify under the new secret", p.Signature)
	}

	// Removing it; then types with no url stored.
	if v := f.settings(t, f.A.Key, map[string]any{"webhook": nil}); v["webhook"] != nil {
		t.Fatalf("removing the webhook answered %v", v)
	}
	if r := f.Do(t, http.MethodPatch, "/api/v1/me/notifications", f.A.Key, map[string]any{"webhook": map[string]any{"types": []string{"decision"}}}); r.Status != 400 ||
		r.ErrorMessage() != "webhook url is required" {
		t.Fatalf("types with no url: status %d %q", r.Status, r.ErrorMessage())
	}
	// A webhook set without types takes every type.
	v = f.settings(t, f.A.Key, map[string]any{"webhook": map[string]any{"url": "http://h.example/y"}})
	if fmt.Sprint(webhookOf(v)["types"]) != fmt.Sprint(types) {
		t.Fatalf("a webhook without types answered %v", v)
	}
}

func TestSettings_ConcurrentChanges(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.settings(t, f.A.Key, map[string]any{"webhook": map[string]any{"url": "https://h.example/x"}})
	for i := range 30 {
		on, typ := i%2 == 0, []string{"request", "decision"}[i%2]
		var wg sync.WaitGroup
		for _, body := range []map[string]any{
			{"browser": map[string]any{"answer": on}},
			{"webhook": map[string]any{"types": []string{typ}}},
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if r := f.Do(t, http.MethodPatch, "/api/v1/me/notifications", f.A.Key, body); r.Status != http.StatusOK {
					t.Errorf("PATCH %v: status %d %s", body, r.Status, r.Body)
				}
			}()
		}
		wg.Wait()
		r := f.Do(t, http.MethodGet, "/api/v1/me/notifications", f.A.Key, nil)
		var v struct {
			Browser map[string]bool `json:"browser"`
			Webhook struct {
				Types []string `json:"types"`
			} `json:"webhook"`
		}
		r.JSON(t, &v)
		if v.Browser["answer"] != on || fmt.Sprint(v.Webhook.Types) != fmt.Sprint([]string{typ}) {
			t.Fatalf("round %d: two changes at once left browser %v and types %v, want answer %v and [%s]", i, v.Browser, v.Webhook.Types, on, typ)
		}
	}
}

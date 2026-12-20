package decisions_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/decisions"
)

func TestDecisionFlow(t *testing.T) {
	f := newFixture(t)
	var mu sync.Mutex
	var bodies [][]byte
	var signatures []string
	rc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies, signatures = append(bodies, b), append(signatures, r.Header.Get("X-Outpost-Signature"))
		mu.Unlock()
	}))
	t.Cleanup(rc.Close)
	r := f.Do(t, http.MethodPatch, "/api/v1/me/notifications", f.A.Key, map[string]any{"webhook": map[string]any{"url": rc.URL, "types": []string{"decision"}}})
	var settings struct {
		Webhook struct {
			Secret string `json:"secret"`
		} `json:"webhook"`
	}
	r.JSON(t, &settings)
	if r.Status != http.StatusOK || settings.Webhook.Secret == "" {
		t.Fatalf("setting the webhook: status %d %s", r.Status, r.Body)
	}

	var calls int
	prev := decisions.OnAnswer("plan", func(_ context.Context, _ decisions.Decision, a decisions.Answer) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return nil
	})
	t.Cleanup(func() { decisions.OnAnswer("plan", prev) })
	d := f.created(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Ship the plan?"})

	if r := f.answer(t, f.A.Key, d.ID, map[string]any{"option": "approve"}); r.Status != http.StatusOK {
		t.Fatalf("answering: status %d %s", r.Status, r.Body)
	}
	if r := f.answer(t, f.A.Key, d.ID, map[string]any{"option": "revise"}); r.Status != http.StatusConflict ||
		r.ErrorMessage() != "decision already answered: approve by ada" {
		t.Fatalf("answering again: status %d %q", r.Status, r.ErrorMessage())
	}
	if r := f.answer(t, f.tok, d.ID, map[string]any{"option": "revise"}); r.Status != http.StatusForbidden {
		t.Fatalf("answering with the session token: status %d %q", r.Status, r.ErrorMessage())
	}
	if got := f.rowOf(t, d.ID); got[:len("answered|approve|")] != "answered|approve|" {
		t.Fatalf("the decision is %s", got)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		n := len(bodies)
		mu.Unlock()
		if n == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 || len(bodies) != 1 {
		t.Fatalf("the handler ran %d times and the receiver got %d bodies, want 1 and 1", calls, len(bodies))
	}
	var body map[string]any
	if err := json.Unmarshal(bodies[0], &body); err != nil || body["type"] != "decision" || body["link"] != "/decisions/"+d.ID {
		t.Fatalf("the receiver got %s (%v)", bodies[0], err)
	}
	mac := hmac.New(sha256.New, []byte(settings.Webhook.Secret))
	mac.Write(bodies[0])
	if signatures[0] != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("the signature %q does not verify", signatures[0])
	}
}

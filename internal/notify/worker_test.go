package notify_test

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/decisions"
	"github.com/agent-fox-dev/outpost/internal/server"
)

func TestWorker_Faults(t *testing.T) {
	t.Parallel()
	manual := func(o *server.Options) { o.NotifyTick = time.Hour }
	webhookRow := func(t *testing.T, f *fixture) (attempts int, nextAt, lastError string) {
		t.Helper()
		if err := f.DB().SqlDB.QueryRow(`SELECT attempts, next_at, last_error FROM outpost_deliveries WHERE target = 'webhook'`).
			Scan(&attempts, &nextAt, &lastError); err != nil {
			t.Fatal(err)
		}
		return attempts, nextAt, lastError
	}

	t.Run("an attempt that landed is not made again", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, manual)
		rc := newReceiver(t, f.clock)
		f.hooked(t, rc.URL, "decision")
		f.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Once"})
		w := f.Notify()
		// Another round delivers it after this round read it as due.
		var nested atomic.Bool
		w.SetAfterDue(func() {
			if nested.CompareAndSwap(false, true) {
				if err := w.RunOnce(f.ctx()); err != nil {
					t.Error(err)
				}
			}
		})
		if err := w.RunOnce(f.ctx()); err != nil {
			t.Fatal(err)
		}
		if n := len(rc.got()); n != 1 || f.deliveryState(t) != "delivered" {
			t.Fatalf("the receiver got %d POSTs and the delivery is %s, want 1 and delivered", n, f.deliveryState(t))
		}
	})

	t.Run("an attempt that cannot be made is a failed attempt", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, manual)
		rc := newReceiver(t, f.clock)
		f.hooked(t, rc.URL, "decision")
		if _, err := f.DB().SqlDB.Exec(`UPDATE outpost_notify_settings SET webhook_secret = X'00'`); err != nil {
			t.Fatal(err)
		}
		f.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Unsealable"})
		start := f.clock.Now()
		if err := f.Notify().RunOnce(f.ctx()); err != nil {
			t.Fatal(err)
		}
		attempts, nextAt, lastError := webhookRow(t, f)
		if want := start.Add(time.Minute).UTC().Format(audit.TimeLayout); attempts != 1 || nextAt != want || lastError == "" {
			t.Fatalf("after the attempt: attempts %d, next at %s, last error %q; want 1, %s and the error", attempts, nextAt, lastError, want)
		}
		if len(rc.got()) != 0 {
			t.Fatalf("the receiver got %d POSTs", len(rc.got()))
		}
	})

	t.Run("a webhook removed before its delivery", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, manual)
		rc := newReceiver(t, f.clock)
		f.hooked(t, rc.URL, "decision")
		f.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Gone"})
		f.settings(t, f.A.Key, map[string]any{"webhook": nil})
		var id string
		if err := f.DB().SqlDB.QueryRow(`SELECT notification_id FROM outpost_deliveries WHERE target = 'webhook'`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for _, wait := range []time.Duration{0, time.Minute, 3 * time.Minute, 6 * time.Minute} {
			f.clock.Advance(wait)
			if err := f.Notify().RunOnce(f.ctx()); err != nil {
				t.Fatal(err)
			}
		}
		if attempts, _, lastError := webhookRow(t, f); attempts != 4 || lastError != "the webhook was removed" || f.deliveryState(t) != "failed" {
			t.Fatalf("the delivery is %s after %d attempts, last error %q", f.deliveryState(t), attempts, lastError)
		}
		if line := "notification " + id + " to (no webhook) failed: the webhook was removed"; !strings.Contains(f.log.String(), line) {
			t.Fatalf("the log lacks %q:\n%s", line, f.log.String())
		}
	})

	t.Run("stop interrupts a running command", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		started := filepath.Join(dir, "started")
		f := newFixture(t, func(o *server.Options) { o.NotifyCommand = "touch " + started + "; sleep 60" })
		f.decide(t, decisions.New{Kind: "plan", TaskNumber: 1, Title: "Slow"})
		eventually(t, "the command", func() bool { _, err := os.Stat(started); return err == nil })
		begin := time.Now()
		f.Notify().Stop()
		if took := time.Since(begin); took > 5*time.Second {
			t.Fatalf("stopping took %v with a command running", took)
		}
		var attempts int
		var state string
		if err := f.DB().SqlDB.QueryRow(`SELECT attempts, state FROM outpost_deliveries WHERE target = 'command'`).Scan(&attempts, &state); err != nil {
			t.Fatal(err)
		}
		if attempts != 0 || state != "pending" {
			t.Fatalf("the interrupted delivery is %s with %d attempts, want pending with 0", state, attempts)
		}
	})
}

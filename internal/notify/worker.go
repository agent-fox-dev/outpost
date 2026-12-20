package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/clock"
	"github.com/agent-fox-dev/outpost/internal/vault"
)

// Tick is how often the worker looks for due deliveries by default.
const Tick = 5 * time.Second

// The bounds of an attempt.
const (
	WebhookTimeout = 10 * time.Second
	CommandTimeout = 30 * time.Second
)

// retryAfter is the wait after each failed attempt; a delivery fails for
// good at the attempt after the last.
var retryAfter = []time.Duration{time.Minute, 3 * time.Minute, 6 * time.Minute}

// Worker delivers the due deliveries: a webhook POST of the member's
// notification, or the notify command run with the event.
type Worker struct {
	db      *sql.DB
	vault   *vault.Vault
	command string
	log     *slog.Logger
	now     func() time.Time
	client  *http.Client

	mu       sync.Mutex
	inFlight map[string]bool
	wg       sync.WaitGroup
	stopOnce sync.Once
	stop     chan struct{}
}

// NewWorker makes the worker of the database; command is the notify
// command, empty for none, and now the server's clock (nil for time.Now).
func NewWorker(db *sql.DB, v *vault.Vault, command string, log *slog.Logger, now func() time.Time) *Worker {
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = slog.Default()
	}
	return &Worker{
		db: db, vault: v, command: command, log: log, now: now,
		client:   &http.Client{Timeout: WebhookTimeout},
		inFlight: map[string]bool{}, stop: make(chan struct{}),
	}
}

// Start runs the due deliveries every tick, each in a goroutine of its
// own, until Stop; an attempt never holds the next tick.
func (w *Worker) Start(every time.Duration) {
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-w.stop:
				return
			case <-ticker.C:
				if _, err := w.launch(clock.With(context.Background(), w.now)); err != nil {
					w.log.Warn("reading the due notifications", "error", err)
				}
			}
		}
	}()
}

// Stop ends the loop and waits for the attempts under way.
func (w *Worker) Stop() {
	w.stopOnce.Do(func() { close(w.stop) })
	w.wg.Wait()
}

// RunOnce makes the attempts due by the context's clock and waits for
// them.
func (w *Worker) RunOnce(ctx context.Context) error {
	done, err := w.launch(ctx)
	done.Wait()
	return err
}

// delivery is a due delivery.
type delivery struct {
	id, target, notificationID, eventID string
	attempts                            int
}

// launch starts an attempt of each due delivery not already under way,
// and answers the group of those attempts.
func (w *Worker) launch(ctx context.Context) (*sync.WaitGroup, error) {
	done := &sync.WaitGroup{}
	select {
	case <-w.stop:
		return done, nil
	default:
	}
	now := clock.From(ctx)()
	rows, err := w.db.QueryContext(ctx, `SELECT id, target, COALESCE(notification_id, ''), COALESCE(event_id, ''), attempts
		FROM outpost_deliveries WHERE state = ? AND next_at <= ? ORDER BY next_at, id`, statePending, now.UTC().Format(audit.TimeLayout))
	if err != nil {
		return done, err
	}
	var due []delivery
	for rows.Next() {
		var d delivery
		if err := rows.Scan(&d.id, &d.target, &d.notificationID, &d.eventID, &d.attempts); err != nil {
			rows.Close()
			return done, err
		}
		due = append(due, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return done, err
	}
	for _, d := range due {
		w.mu.Lock()
		busy := w.inFlight[d.id]
		w.inFlight[d.id] = true
		w.mu.Unlock()
		if busy {
			continue
		}
		done.Add(1)
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			defer done.Done()
			defer func() {
				w.mu.Lock()
				delete(w.inFlight, d.id)
				w.mu.Unlock()
			}()
			w.attempt(context.WithoutCancel(ctx), d, now)
		}()
	}
	return done, nil
}

// attempt makes one attempt of d at the time at, and records what came
// of it.
func (w *Worker) attempt(ctx context.Context, d delivery, at time.Time) {
	var target, reason string
	var err error
	if d.target == targetWebhook {
		target, reason, err = w.post(ctx, d.notificationID)
	} else {
		if w.command == "" {
			// No command is configured: there is nothing to run.
			_, _ = w.db.ExecContext(ctx, `DELETE FROM outpost_deliveries WHERE id = ?`, d.id)
			return
		}
		reason, err = w.run(ctx, d.eventID)
	}
	if err != nil {
		w.log.Warn("delivering a notification", "delivery", d.id, "error", err)
		return
	}
	if reason == "" {
		_, err = w.db.ExecContext(ctx, `UPDATE outpost_deliveries SET state = 'delivered', attempts = attempts + 1, last_error = ''
			WHERE id = ?`, d.id)
	} else {
		err = w.failed(ctx, d, at, target, reason)
	}
	if err != nil {
		w.log.Warn("recording a notification's delivery", "delivery", d.id, "error", err)
	}
}

// failed records a failed attempt of d made at the time at: retried after
// the wait of its number, or failed for good with the log line.
func (w *Worker) failed(ctx context.Context, d delivery, at time.Time, target, reason string) error {
	attempts := d.attempts + 1
	if attempts <= len(retryAfter) {
		_, err := w.db.ExecContext(ctx, `UPDATE outpost_deliveries SET attempts = ?, next_at = ?, last_error = ? WHERE id = ?`,
			attempts, at.Add(retryAfter[attempts-1]).UTC().Format(audit.TimeLayout), reason, d.id)
		return err
	}
	if _, err := w.db.ExecContext(ctx, `UPDATE outpost_deliveries SET state = 'failed', attempts = ?, last_error = ? WHERE id = ?`,
		attempts, reason, d.id); err != nil {
		return err
	}
	if d.target == targetWebhook {
		w.log.Error(fmt.Sprintf("notification %s to %s failed: %s", d.notificationID, target, reason))
	} else {
		w.log.Error(fmt.Sprintf("event %s to command failed: %s", d.eventID, reason))
	}
	return nil
}

// payload is what a webhook receives of the notification (where n.id) or
// the command of the event (where e.id).
func (w *Worker) payload(ctx context.Context, where string, id string) (map[string]any, error) {
	var eventID, notificationID, typ, title, body, link, eventAt, notifiedAt string
	err := w.db.QueryRowContext(ctx, `SELECT e.id, COALESCE(n.id, ''), e.type, e.title, e.body, e.link, e.created_at,
		COALESCE(n.created_at, '') FROM outpost_notify_events e LEFT JOIN outpost_notifications n ON n.event_id = e.id
		WHERE `+where+` = ? LIMIT 1`, id).Scan(&eventID, &notificationID, &typ, &title, &body, &link, &eventAt, &notifiedAt)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"type": typ, "title": title, "body": body, "link": link}
	if where == "n.id" {
		out["id"], out["created_at"] = notificationID, notifiedAt
	} else {
		out["event_id"], out["created_at"] = eventID, eventAt
	}
	return out, nil
}

// post POSTs the notification to its member's webhook, signed, and
// answers the url and the reason it failed, "" when delivered.
func (w *Worker) post(ctx context.Context, notificationID string) (target, reason string, err error) {
	var user string
	if err := w.db.QueryRowContext(ctx, `SELECT user_id FROM outpost_notifications WHERE id = ?`, notificationID).Scan(&user); err != nil {
		return "", "", err
	}
	st, err := load(ctx, w.db, user)
	if err != nil {
		return "", "", err
	}
	if st.WebhookURL == "" {
		return "", "the webhook was removed", nil
	}
	secret, err := w.vault.Open(st.secret)
	if err != nil {
		return st.WebhookURL, "", err
	}
	n, err := w.payload(ctx, "n.id", notificationID)
	if err != nil {
		return st.WebhookURL, "", err
	}
	body, err := json.Marshal(n)
	if err != nil {
		return st.WebhookURL, "", err
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, st.WebhookURL, bytes.NewReader(body))
	if err != nil {
		return st.WebhookURL, err.Error(), nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Outpost-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	resp, err := w.client.Do(req)
	if err != nil {
		var timeout interface{ Timeout() bool }
		if errors.As(err, &timeout) && timeout.Timeout() {
			return st.WebhookURL, "timed out after 10s", nil
		}
		return st.WebhookURL, err.Error(), nil
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return st.WebhookURL, fmt.Sprintf("status %d", resp.StatusCode), nil
	}
	return st.WebhookURL, "", nil
}

// run runs the notify command with the event as one JSON line on its
// standard input, killed with its children after 30 s, and answers the
// reason it failed, "" when it exited 0.
func (w *Worker) run(ctx context.Context, eventID string) (string, error) {
	e, err := w.payload(ctx, "e.id", eventID)
	if err != nil {
		return "", err
	}
	line, err := json.Marshal(e)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, CommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", w.command)
	cmd.Stdin = bytes.NewReader(append(line, '\n'))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	err = cmd.Run()
	switch {
	case ctx.Err() != nil:
		return "timed out after 30s", nil
	case err != nil:
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return fmt.Sprintf("exit status %d", exit.ExitCode()), nil
		}
		return err.Error(), nil
	}
	return "", nil
}

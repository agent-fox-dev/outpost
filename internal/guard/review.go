package guard

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/events"
	"github.com/agent-fox-dev/outpost/internal/tasks"
	"github.com/agent-fox-dev/outpost/internal/vault"
)

// The reasons Outpost gives itself.
const (
	ReasonTaskEnded    = "the task ended"
	ReasonSessionEnded = "the session ended"
	reasonNoVerdict    = "the reviewer gave no verdict"
	byReviewer         = "reviewer"
)

// ReviewDir is where the reviewer runs: an empty directory, so that
// nothing the agent wrote is in its context.
const ReviewDir = HomeDir + "/.outpost/review"

// ReviewConfigDir holds each review's own empty Claude Code configuration
// directory, so that the user settings and memory the agent can write in
// its home are no part of the reviewer's context.
const ReviewConfigDir = HomeDir + "/.outpost/review-config"

// sourcePrefix marks the requests that ask the owner about an action.
const sourcePrefix = "guard"

// EventKind is the transcript kind of the guard's events.
const EventKind = "guard"

// InTime reports whether an answer came in time: at most limit after
// started. It is the one rule that decides it.
func InTime(started, answered time.Time, limit time.Duration) bool {
	return answered.Sub(started) <= limit
}

// ParseReview reads the reviewer's answer: the result text of the one
// JSON object `claude -p --output-format json` prints, and in it the first
// JSON object {"verdict": "allow"|"refuse", "reason"}.
func ParseReview(out []byte) (allow bool, reason string, err error) {
	var top struct {
		Result *string `json:"result"`
	}
	if err := json.Unmarshal(out, &top); err != nil || top.Result == nil {
		return false, "", errors.New(reasonNoVerdict)
	}
	text := *top.Result
	for i := strings.IndexByte(text, '{'); i >= 0; {
		var v struct {
			Verdict *string `json:"verdict"`
			Reason  string  `json:"reason"`
		}
		if json.NewDecoder(strings.NewReader(text[i:])).Decode(&v) == nil && v.Verdict != nil &&
			(*v.Verdict == "allow" || *v.Verdict == "refuse") {
			return *v.Verdict == "allow", v.Reason, nil
		}
		next := strings.IndexByte(text[i+1:], '{')
		if next < 0 {
			break
		}
		i += 1 + next
	}
	return false, "", errors.New(reasonNoVerdict)
}

// Reviewer runs a held action's review and asks the owner when it does
// not allow it.
type Reviewer struct {
	DB      *sql.DB
	Vault   *vault.Vault
	Engine  engine.Engine
	Timeout time.Duration
	Logger  *slog.Logger
	// Env answers the egress proxy's variables of task n's execs.
	Env func(ctx context.Context, n int64) (map[string]string, error)

	mu      sync.Mutex
	running map[string]int // reviews running, by container
}

func (rv *Reviewer) log() *slog.Logger {
	if rv.Logger != nil {
		return rv.Logger
	}
	return slog.Default()
}

// held is what the review reads of an action and its task.
type held struct {
	id, kind, summary, call, host string
	number                        int64
	taskID, title, prompt, owner  string
	container, models             string
}

// Review appends the held event of action id and reviews it: the reviewer
// allows it, or the owner is asked.
func (rv *Reviewer) Review(ctx context.Context, id string) {
	a, err := rv.read(ctx, id)
	if err != nil {
		rv.log().Warn("reading a held action", "action", id, "error", err)
		return
	}
	rv.event(ctx, a.taskID, map[string]any{"id": a.id, "kind": a.kind, "summary": a.summary, "state": StateHeld})
	allow, reason, unavailable := rv.review(ctx, a)
	switch {
	case unavailable != "":
		rv.askOwner(ctx, a, "reviewer unavailable: "+unavailable, "")
	case allow:
		if err := rv.settle(ctx, a.id, true, byReviewer, reason); err != nil && !errors.Is(err, ErrNotUndecided) {
			rv.log().Warn("allowing an action", "action", id, "error", err)
		}
	case reason == reasonNoVerdict || strings.HasPrefix(reason, "the reviewer did not answer"):
		rv.askOwner(ctx, a, reason, "")
	default:
		rv.askOwner(ctx, a, reason, reason)
	}
}

func (rv *Reviewer) read(ctx context.Context, id string) (held, error) {
	var a held
	err := rv.DB.QueryRowContext(ctx, `SELECT g.id, g.kind, g.summary, g.call, g.host, g.task_number,
		t.id, t.title, t.prompt, t.owner_id, t.container_id, w.models
		FROM outpost_guard_actions g JOIN outpost_tasks t ON t.number = g.task_number JOIN outpost_workspaces w ON w.id = t.workspace_id
		WHERE g.id = ?`, id).Scan(&a.id, &a.kind, &a.summary, &a.call, &a.host, &a.number,
		&a.taskID, &a.title, &a.prompt, &a.owner, &a.container, &a.models)
	return a, err
}

// review runs the reviewer on the action: allow or not with its reason,
// or why there is no reviewer.
func (rv *Reviewer) review(ctx context.Context, a held) (allow bool, reason, unavailable string) {
	var models map[string]struct {
		Model    string `json:"model"`
		Provider string `json:"provider"`
	}
	_ = json.Unmarshal([]byte(a.models), &models)
	m, ok := models["reviewer"]
	switch {
	case !ok || m.Model == "":
		return false, "", "the workspace sets no reviewer model"
	case m.Provider != "" && m.Provider != "anthropic":
		return false, "", fmt.Sprintf("the reviewer model %s is not a claude model", m.Model)
	}
	// The owner's own account, never a team key: the review is theirs.
	// The credential stays on the server: the reviewer gets the
	// placeholder the egress proxy answers with it, and the proxy's
	// variables.
	kind, err := tasks.ReviewerKind(ctx, rv.DB, a.owner)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", "the owner has no claude-code account"
	}
	if err != nil {
		return false, "", err.Error()
	}
	env, err := agent.ClaudeCredentialEnv(kind, tasks.ReviewerPrefix)
	if err != nil {
		return false, "", err.Error()
	}
	if rv.Env != nil {
		proxy, err := rv.Env(ctx, a.number)
		if err != nil {
			return false, "", err.Error()
		}
		maps.Copy(env, proxy)
	}
	config := ReviewConfigDir + "/" + a.id
	env["HOME"], env["PATH"], env["CLAUDE_CONFIG_DIR"] = HomeDir, agent.Path, config
	if err := rv.prepare(ctx, a.container, config); err != nil {
		return false, "", err.Error()
	}
	defer rv.finish(a.container, config)
	out, err := rv.run(ctx, a.container, engine.ExecSpec{
		Cmd: []string{"claude", "-p", reviewPrompt(a), "--model", m.Model, "--output-format", "json", "--setting-sources", "user"},
		Env: env, Workdir: ReviewDir, User: agent.User,
	})
	if err != nil {
		return false, err.Error(), ""
	}
	allow, reason, err = ParseReview(out)
	if err != nil {
		return false, err.Error(), ""
	}
	return allow, reason, ""
}

// prepare makes the review's empty directories: its configuration
// directory, and the directory it runs in, emptied only when no other
// review runs in the container, since they share it.
func (rv *Reviewer) prepare(ctx context.Context, container, config string) error {
	rv.mu.Lock()
	defer rv.mu.Unlock()
	script := "rm -rf " + config + " && mkdir -p " + config + " " + ReviewDir
	if rv.running[container] == 0 {
		script = "rm -rf " + ReviewDir + " && " + script
	}
	if _, err := execIn(ctx, rv.Engine, container, []string{"sh", "-c", script}, nil, ""); err != nil {
		return err
	}
	if rv.running == nil {
		rv.running = map[string]int{}
	}
	rv.running[container]++
	return nil
}

// finish removes the review's configuration directory once it ended.
func (rv *Reviewer) finish(container, config string) {
	rv.mu.Lock()
	if rv.running[container]--; rv.running[container] <= 0 {
		delete(rv.running, container)
	}
	rv.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := execIn(ctx, rv.Engine, container, []string{"rm", "-rf", config}, nil, ""); err != nil {
		rv.log().Warn("removing a review's configuration", "dir", config, "error", err)
	}
}

// run runs the reviewer's exec, killed when it has not answered within
// the timeout.
func (rv *Reviewer) run(ctx context.Context, container string, spec engine.ExecSpec) ([]byte, error) {
	limit := rv.Timeout
	timedOut := fmt.Errorf("the reviewer did not answer within %s", limit)
	started := time.Now()
	proc, err := rv.Engine.Exec(ctx, container, spec)
	if err != nil {
		return nil, err
	}
	_ = proc.Stdin().Close()
	if e := proc.Stderr(); e != nil {
		go func() { _, _ = io.Copy(io.Discard, e) }()
	}
	done := make(chan []byte, 1)
	go func() {
		out, _ := io.ReadAll(proc.Stdout())
		_, _ = proc.Wait()
		done <- out
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case out := <-done:
		if !InTime(started, time.Now(), limit) {
			return nil, timedOut
		}
		return out, nil
	case <-timer.C:
		_ = proc.Kill()
		return nil, timedOut
	}
}

// reviewPrompt asks the reviewer for a verdict on the action, with the
// task's title and prompt for what the task is for.
func reviewPrompt(a held) string {
	var b bytes.Buffer
	fmt.Fprintf(&b, "You review one action of a coding agent working on a task, before it runs.\n\n")
	fmt.Fprintf(&b, "The task: %s\n\nIts prompt:\n%s\n\n", a.title, a.prompt)
	fmt.Fprintf(&b, "The action, a %s: %s\n\nThe tool call:\n%s\n\n", a.kind, a.summary, a.call)
	fmt.Fprintf(&b, "Allow it only when the task needs it and it reaches no further than the task asks. ")
	fmt.Fprintf(&b, `Answer with one JSON object and nothing else: {"verdict": "allow" or "refuse", "reason": "<one sentence>"}`)
	return b.String()
}

// askOwner asks the task's owner about the held action, with the reason
// the reviewer did not allow it; review is the reviewer's refusal, ""
// when it gave none.
func (rv *Reviewer) askOwner(ctx context.Context, a held, reason, review string) {
	var requestID string
	err := events.WithTx(ctx, rv.DB, func(tx *sql.Tx) error {
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM outpost_guard_actions WHERE id = ?`, a.id).Scan(&state); err != nil {
			return err
		}
		if state != StateHeld {
			return ErrNotUndecided
		}
		req, err := asks.CreateRequest(ctx, tx, asks.RequestSpec{
			TaskNumber: a.number, Kind: asks.KindConfirm, Question: fmt.Sprintf("Allow %s: %s?", a.kind, a.summary),
			To: a.owner, Source: sourcePrefix + ":" + a.id,
		})
		if err != nil {
			return err
		}
		requestID = req.ID
		_, err = tx.ExecContext(ctx, `UPDATE outpost_guard_actions SET state = ?, request_id = ?, reason = ?, review = ? WHERE id = ?`,
			StateAsked, req.ID, reason, review, a.id)
		return err
	})
	switch {
	case errors.Is(err, ErrNotUndecided):
		return
	case err != nil:
		// The task was archived meanwhile, or the request could not be
		// made: the action cannot wait for anyone.
		rv.log().Warn("asking the owner about an action", "action", a.id, "error", err)
		if err := rv.settle(ctx, a.id, false, "", ReasonTaskEnded); err != nil && !errors.Is(err, ErrNotUndecided) {
			rv.log().Warn("refusing an action", "action", a.id, "error", err)
		}
		return
	}
	rv.event(ctx, a.taskID, map[string]any{"id": a.id, "state": StateAsked, "request_id": requestID, "reason": reason})
}

// settle decides the action and appends its guard event; an allowed
// network action's host is allowed to its task from then on.
func (rv *Reviewer) settle(ctx context.Context, id string, allow bool, by, reason string) error {
	return Settle(ctx, rv.DB, id, allow, by, reason)
}

// Settle decides the undecided action id through Decide, allowing an
// allowed network action's host to its task, and appends the guard event.
func Settle(ctx context.Context, db *sql.DB, id string, allow bool, by, reason string) error {
	var taskID string
	err := events.WithTx(ctx, db, func(tx *sql.Tx) error {
		var n int64
		var kind, host string
		if err := tx.QueryRowContext(ctx, `SELECT g.task_number, g.kind, g.host, t.id FROM outpost_guard_actions g
			JOIN outpost_tasks t ON t.number = g.task_number WHERE g.id = ?`, id).Scan(&n, &kind, &host, &taskID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: %s", ErrNotUndecided, id)
			}
			return err
		}
		if err := Decide(ctx, tx, id, allow, by, reason); err != nil {
			return err
		}
		if allow && kind == KindNetwork && host != "" {
			_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO outpost_task_hosts (task_number, host) VALUES (?, ?)`, n, host)
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	state := StateRefused
	if allow {
		state = StateAllowed
	}
	data := map[string]any{"id": id, "state": state, "by": by}
	if reason != "" {
		data["reason"] = reason
	}
	if _, err := tasks.AppendEvent(context.WithoutCancel(ctx), db, taskID, EventKind, "", data); err != nil {
		slog.Warn("appending a guard event", "action", id, "error", err)
	}
	return nil
}

// event appends a guard event to the task's transcript.
func (rv *Reviewer) event(ctx context.Context, taskID string, data map[string]any) {
	if _, err := tasks.AppendEvent(context.WithoutCancel(ctx), rv.DB, taskID, EventKind, "", data); err != nil {
		rv.log().Warn("appending a guard event", "task", taskID, "error", err)
	}
}

// Answered decides the action an owner's request asked about: yes allows
// it, no refuses it, by the answerer's username; nothing is sent to the
// agent. It is asks' answer handler for the requests of prefix "guard".
func Answered(ctx context.Context, db *sql.DB, a asks.Ask, answererID, answer string) error {
	id := strings.TrimPrefix(a.Source, sourcePrefix+":")
	var username string
	if err := db.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, answererID).Scan(&username); err != nil {
		return err
	}
	if answer == "yes" {
		return Settle(ctx, db, id, true, username, "")
	}
	var review string
	if err := db.QueryRowContext(ctx, `SELECT review FROM outpost_guard_actions WHERE id = ?`, id).Scan(&review); err != nil {
		return err
	}
	reason := "refused by " + username
	if review != "" {
		reason = "refused by the reviewer: " + review + "; " + reason
	}
	return Settle(ctx, db, id, false, username, reason)
}

// RegisterAnswers makes asks decide the actions of guard requests.
func RegisterAnswers() {
	asks.RegisterAnswerHandler(sourcePrefix, Answered)
}

// EndTask refuses task n's undecided actions for the reason and cancels
// their requests: its task or its session ended.
func EndTask(ctx context.Context, db *sql.DB, n int64, reason string) {
	if err := endWhere(ctx, db, `task_number = ? AND state IN ('held', 'asked')`, reason, n); err != nil {
		slog.Warn("refusing the actions of an ended task", "task", n, "error", err)
	}
}

// RecoverAtStart refuses every undecided action a stopped server left,
// and cancels their requests: a restart ends the agents' sessions.
func RecoverAtStart(ctx context.Context, db *sql.DB) error {
	return endWhere(ctx, db, `state IN ('held', 'asked')`, ReasonSessionEnded)
}

func endWhere(ctx context.Context, db *sql.DB, where, reason string, args ...any) error {
	rows, err := db.QueryContext(ctx, `SELECT id, COALESCE(request_id, '') FROM outpost_guard_actions WHERE `+where+
		` ORDER BY created_at, rowid`, args...)
	if err != nil {
		return err
	}
	type pending struct{ id, request string }
	var list []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.request); err != nil {
			rows.Close()
			return err
		}
		list = append(list, p)
	}
	rows.Close()
	for _, p := range list {
		if p.request != "" {
			if _, err := db.ExecContext(ctx, `UPDATE outpost_asks SET state = ? WHERE id = ? AND state = ?`,
				asks.StateCancelled, p.request, asks.StateOpen); err != nil {
				slog.Warn("cancelling a guard request", "request", p.request, "error", err)
			}
		}
		if err := Settle(ctx, db, p.id, false, "", reason); err != nil && !errors.Is(err, ErrNotUndecided) {
			slog.Warn("refusing an action", "action", p.id, "error", err)
		}
	}
	return rows.Err()
}

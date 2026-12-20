package sessions_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/txsvc/apikit"

	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/server"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/sessions"
)

// sessionTokens counts task n's rows in outpost_session_tokens.
func sessionTokens(t testing.TB, s *servertest.Server, n int64) int {
	t.Helper()
	var k int
	if err := s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_session_tokens WHERE task_number = ?`, n).Scan(&k); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestSessionToken_Renewed(t *testing.T) {
	if sessions.RenewEvery != 10*time.Minute {
		t.Fatalf("RenewEvery %v, want 10 minutes", sessions.RenewEvery)
	}
	s := servertest.NewSessions(t)
	if got := s.Server.Server().SessionRenewEvery(); got != sessions.RenewEvery {
		t.Fatalf("the default renewal interval %v, want %v", got, sessions.RenewEvery)
	}
	one := s.CreateTask(t, s.A.Key, "say 1")
	two := s.CreateTask(t, s.A.Key, "say 1")
	s.WaitState(t, one, "idle")
	s.WaitState(t, two, "idle")
	t1, t2 := tokenOf(t, s, one), tokenOf(t, s, two)
	now := time.Now()
	expireAt(t, s.Server, t1, now.Add(2*time.Hour-time.Minute))
	expireAt(t, s.Server, t2, now.Add(2*time.Hour+time.Minute))

	if err := sessions.Renew(ctx, s.DB(), s.Local, now); err != nil {
		t.Fatal(err)
	}
	renewed := tokenOf(t, s, one)
	if renewed == t1 {
		t.Fatal("task 1's token file still holds the old token")
	}
	info, err := apikit.ValidateCredential(ctx, s.DB(), renewed)
	if err != nil || info.UserID != s.A.ID {
		t.Fatalf("apikit refuses the renewed token: %v", err)
	}
	var expires string
	var task int64
	if err := s.DB().SqlDB.QueryRow(`SELECT task_number, expires_at FROM outpost_session_tokens WHERE token_id = ?`, tokenID(renewed)).
		Scan(&task, &expires); err != nil || task != one {
		t.Fatalf("the renewed token's row: task %d, %v", task, err)
	}
	if exp, err := time.Parse(apikitTime, expires); err != nil || exp.Before(now.Add(24*time.Hour-time.Minute)) || exp.After(now.Add(24*time.Hour+time.Minute)) {
		t.Fatalf("the renewed token expires %q, want about now+24h", expires)
	}
	if sessionTokens(t, s.Server, one) != 2 {
		t.Fatalf("task 1 has %d token rows, want the old and the new", sessionTokens(t, s.Server, one))
	}
	if got := status(t, s.Server, t1, "/api/v1/tasks/1"); got != http.StatusOK {
		t.Fatalf("the old token after the renewal: status %d, want 200", got)
	}
	if r := s.Do(t, http.MethodGet, "/api/v1/tasks", t1, nil); r.Status != http.StatusForbidden || r.ErrorMessage() != "this token is limited to task 1" {
		t.Fatalf("the old token on GET /tasks: status %d %q", r.Status, r.ErrorMessage())
	}
	if tokenOf(t, s, two) != t2 || sessionTokens(t, s.Server, two) != 1 {
		t.Fatal("task 2's token, with more than 2 hours left, was renewed")
	}

	quick := servertest.NewSessions(t, servertest.WithOptions(func(o *server.Options) { o.SessionRenewEvery = 50 * time.Millisecond }))
	n := quick.CreateTask(t, quick.A.Key, "say 1")
	quick.WaitState(t, n, "idle")
	old := tokenOf(t, quick, n)
	expireAt(t, quick.Server, old, time.Now().Add(time.Hour))
	waitFor(t, "the running server renewed the token", time.Second, func() bool { return tokenOf(t, quick, n) != old })
}

// failingExec is an engine whose every exec fails.
type failingExec struct{ engine.Engine }

func (failingExec) Exec(context.Context, string, engine.ExecSpec) (engine.Proc, error) {
	return nil, errors.New("exec refused")
}

func TestSessionToken_RenewedAgainAfterAFailedWrite(t *testing.T) {
	s := servertest.NewSessions(t)
	n := s.CreateTask(t, s.A.Key, "say 1")
	s.WaitState(t, n, "idle")
	old := tokenOf(t, s, n)
	now := time.Now()
	expireAt(t, s.Server, old, now.Add(time.Hour))

	if err := sessions.Renew(ctx, s.DB(), failingExec{s.Local}, now); err == nil {
		t.Fatal("a renewal whose token could not be written: no error")
	}
	if tokenOf(t, s, n) != old {
		t.Fatal("the token file changed although the write failed")
	}
	// The next pass renews again: the token never written does not count.
	if err := sessions.Renew(ctx, s.DB(), s.Local, now); err != nil {
		t.Fatal(err)
	}
	if tokenOf(t, s, n) == old {
		t.Fatal("the pass after a failed write did not renew the token")
	}
}

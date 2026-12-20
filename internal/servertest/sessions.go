package servertest

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// Member is a member of a Sessions server, with the claude-code API key
// account it holds.
type Member struct {
	ID, Key string
	Account Account
}

// Sessions is a test server whose tasks run their sessions on the local
// engine with the fake agent as claude and codex, with an Admin, a plain
// Git workspace and the members A (login ada) and B (login bob), each
// holding a claude-code API key account.
type Sessions struct {
	*Server
	Local *enginetest.Local
	// Workspace is the name of the Git workspace, Repo its repository.
	Workspace string
	Repo      *gitrepo.Repo

	// Admin is the team's first Admin, who holds no account.
	Admin Member
	A, B  Member
	// C and D are members of a NewShared server only: C holds a
	// claude-code API key account, D none.
	C, D Member
}

// NewSessions starts a Sessions server with the options.
func NewSessions(t testing.TB, opts ...Option) *Sessions {
	t.Helper()
	s := newSessions(t, opts)
	s.A.ID, s.A.Key = s.MakeMember(t, "ada")
	s.B.ID, s.B.Key = s.MakeMember(t, "bob")
	s.A.Account = s.ConnectAccount(t, s.A.Key, "claude-code", "api_key", "ada-key")
	s.B.Account = s.ConnectAccount(t, s.B.Key, "claude-code", "api_key", "bob-key")
	s.serveWorkspace(t)
	return s
}

// NewShared starts a Sessions server for tasks shared among members: A
// (login a), B (b) and C (c), each holding a claude-code API key account,
// and D (d), who holds none.
func NewShared(t testing.TB, opts ...Option) *Sessions {
	t.Helper()
	s := newSessions(t, opts)
	for _, m := range []struct {
		member *Member
		login  string
	}{{&s.A, "a"}, {&s.B, "b"}, {&s.C, "c"}, {&s.D, "d"}} {
		m.member.ID, m.member.Key = s.MakeMember(t, m.login)
		if m.login != "d" {
			m.member.Account = s.ConnectAccount(t, m.member.Key, "claude-code", "api_key", m.login+"-key")
		}
	}
	s.serveWorkspace(t)
	return s
}

// newSessions starts the server on the local engine with the fake agent,
// and reads its Admin.
func newSessions(t testing.TB, opts []Option) *Sessions {
	t.Helper()
	local := enginetest.New()
	t.Cleanup(func() { _ = local.Close() })
	local.PathDirs(agenttest.Install(t))
	s := &Sessions{Local: local, Workspace: "app"}
	s.Server = New(t, append([]Option{WithEngine(local)}, opts...)...)
	s.Admin.ID, s.Admin.Key = s.Server.AdminKey(t)
	return s
}

// serveWorkspace registers the Git workspace over a new repository served
// by plain Git.
func (s *Sessions) serveWorkspace(t testing.TB) {
	t.Helper()
	s.Repo = gitrepo.New(t)
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", s.Repo)
	r := s.Do(t, http.MethodPost, "/api/v1/workspaces", s.Admin.Key, map[string]any{
		"name": s.Workspace, "hub": "git", "repo": srv.RepoURL(), "default_branch": "main",
		"health_command": "test -f README.md", "image": "registry.test/outpost/app:1",
	})
	if r.Status != http.StatusCreated {
		t.Fatalf("registering the workspace: status %d: %s", r.Status, r.Body)
	}
}

// WorkspaceID is the id of the Git workspace.
func (s *Sessions) WorkspaceID(t testing.TB) string {
	t.Helper()
	var id string
	if err := s.DB().SqlDB.QueryRow(`SELECT id FROM outpost_workspaces WHERE name = ?`, s.Workspace).Scan(&id); err != nil {
		t.Fatalf("reading the workspace's id: %v", err)
	}
	return id
}

// CreateTask creates a claude-code task on the workspace with the prompt
// through the credential, and returns its number.
func (s *Sessions) CreateTask(t testing.TB, credential, prompt string) int64 {
	t.Helper()
	r := s.Do(t, http.MethodPost, "/api/v1/tasks", credential, map[string]any{
		"workspace": s.Workspace, "agent": "claude-code", "model": "sonnet", "prompt": prompt,
	})
	if r.Status != http.StatusCreated {
		t.Fatalf("creating a task: status %d: %s", r.Status, r.Body)
	}
	var v struct {
		Number int64 `json:"number"`
	}
	r.JSON(t, &v)
	return v.Number
}

// State reads the state of task n.
func (s *Sessions) State(t testing.TB, n int64) string {
	t.Helper()
	var state string
	if err := s.DB().SqlDB.QueryRow(`SELECT state FROM outpost_tasks WHERE number = ?`, n).Scan(&state); err != nil {
		t.Fatalf("reading the state of task %d: %v", n, err)
	}
	return state
}

// WaitState waits until task n is in the state, failing the test after
// 20 s, or when the task fails instead.
func (s *Sessions) WaitState(t testing.TB, n int64, state string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		err := s.DB().SqlDB.QueryRow(`SELECT state FROM outpost_tasks WHERE number = ?`, n).Scan(&last)
		if err == nil && last == state {
			return
		}
		if err == nil && last == "failed" && state != "failed" {
			var failure sql.NullString
			_ = s.DB().SqlDB.QueryRow(`SELECT failure FROM outpost_tasks WHERE number = ?`, n).Scan(&failure)
			t.Fatalf("task %d failed: %s", n, failure.String)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("reading the state of task %d: %v", n, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("task %d is %q after 20 s, want %q", n, last, state)
}

// SendMessage sends the message text to task n through the credential with
// the mode ("" for the default), and returns the message's id and state,
// failing the test on anything but 201.
func (s *Sessions) SendMessage(t testing.TB, credential string, n int64, text, mode string) (id, state string) {
	t.Helper()
	body := map[string]any{"text": text}
	if mode != "" {
		body["mode"] = mode
	}
	r := s.Do(t, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/messages", n), credential, body)
	if r.Status != http.StatusCreated {
		t.Fatalf("sending a message to task %d: status %d: %s", n, r.Status, r.Body)
	}
	var m struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}
	r.JSON(t, &m)
	return m.ID, m.State
}

// TurnWorkspaceRed makes the workspace's health command fail and rechecks
// it as the Admin, failing the test unless the recheck answers 200.
func (s *Sessions) TurnWorkspaceRed(t testing.TB) {
	t.Helper()
	path := "/api/v1/workspaces/" + s.Workspace
	if r := s.Do(t, http.MethodPatch, path, s.Admin.Key, map[string]any{"health_command": "false"}); r.Status != http.StatusOK {
		t.Fatalf("changing the health command: status %d: %s", r.Status, r.Body)
	}
	if r := s.Do(t, http.MethodPost, path+"/recheck", s.Admin.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("rechecking the workspace: status %d: %s", r.Status, r.Body)
	}
}

// TurnWorkspaceGreen gives the workspace a health command that passes and
// rechecks it as the Admin.
func (s *Sessions) TurnWorkspaceGreen(t testing.TB) {
	t.Helper()
	path := "/api/v1/workspaces/" + s.Workspace
	if r := s.Do(t, http.MethodPatch, path, s.Admin.Key, map[string]any{"health_command": "true"}); r.Status != http.StatusOK {
		t.Fatalf("changing the health command: status %d: %s", r.Status, r.Body)
	}
	if r := s.Do(t, http.MethodPost, path+"/recheck", s.Admin.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("rechecking the workspace: status %d: %s", r.Status, r.Body)
	}
}

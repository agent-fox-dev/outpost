package tasks_test

import (
	"net/http"
	"strings"
	"testing"
)

// commentView is a diff comment as the API answers it.
type commentView struct {
	ID        string  `json:"id"`
	Path      string  `json:"path"`
	Line      int     `json:"line"`
	Text      string  `json:"text"`
	Author    userRef `json:"author"`
	CreatedAt string  `json:"created_at"`
}

// comment posts a comment on task n's diff through the key, failing the
// test on anything but 201.
func (s *shared) comment(t *testing.T, key string, n int64, path string, line int, text string) commentView {
	t.Helper()
	r := s.Do(t, http.MethodPost, taskPath(n, "comments"), key, map[string]any{"path": path, "line": line, "text": text})
	if r.Status != http.StatusCreated {
		t.Fatalf("a comment on task %d: status %d: %s", n, r.Status, r.Body)
	}
	var v commentView
	r.JSON(t, &v)
	return v
}

func TestComments(t *testing.T) {
	t.Parallel()
	s := newShared(t)
	s.grant(t, s.n, s.B.ID, "driver")
	s.grant(t, s.n, s.C.ID, "watcher")

	s.SendMessage(t, s.A.Key, s.n, "sleep 2", "")
	s.WaitState(t, s.n, "working")
	c := s.comment(t, s.B.Key, s.n, "a.go", 3, "rename x")
	if c.ID == "" || c.Path != "a.go" || c.Line != 3 || c.Text != "rename x" || c.Author != (userRef{s.B.ID, "b"}) {
		t.Fatalf("the comment: %+v", c)
	}
	const sent = "Review comment on a.go:3: rename x"
	// Queued behind the running turn.
	var state, author, source string
	if err := s.DB().SqlDB.QueryRow(`SELECT state, author_id, source FROM outpost_messages WHERE text = ?`, sent).
		Scan(&state, &author, &source); err != nil || state != "queued" || author != s.B.ID || source != "comment" {
		t.Fatalf("the comment's message: %v, state %q by %q from %q; want queued by b from comment", err, state, author, source)
	}
	s.waitEcho(t, s.n, sent)
	for _, e := range ofKind(s.transcriptOf(t, s.n), "user") {
		if e.Data["text"] == sent && (e.Author == nil || *e.Author != s.B.ID) {
			t.Fatalf("the comment reached the agent by %v, want b", e.Author)
		}
	}

	for _, tc := range []struct {
		body map[string]any
		msg  string
	}{
		{map[string]any{"path": "a.go", "line": 0, "text": "x"}, "line must be at least 1"},
		{map[string]any{"path": "a.go", "line": 1.5, "text": "x"}, "line must be at least 1"},
		{map[string]any{"path": "a.go", "text": "x"}, "line must be at least 1"},
		{map[string]any{"path": "", "line": 1, "text": "x"}, "path is required"},
		{map[string]any{"line": 1, "text": "x"}, "path is required"},
		{map[string]any{"path": "a.go", "line": 1, "text": ""}, "comment must be 1 to 10000 characters"},
		{map[string]any{"path": "a.go", "line": 1, "text": strings.Repeat("x", 10001)}, "comment must be 1 to 10000 characters"},
		{map[string]any{"path": "a.go", "line": 1, "text": strings.Repeat("é", 10001)}, "comment must be 1 to 10000 characters"},
	} {
		if r := s.Do(t, http.MethodPost, taskPath(s.n, "comments"), s.A.Key, tc.body); r.Status != http.StatusBadRequest || r.ErrorMessage() != tc.msg {
			t.Fatalf("a comment %v: status %d: %s, want 400 %q", tc.body["path"], r.Status, r.Body, tc.msg)
		}
	}
	for _, text := range []string{strings.Repeat("x", 10000), strings.Repeat("é", 10000)} {
		s.comment(t, s.A.Key, s.n, "a.go", 1, text)
	}
	if r := s.Do(t, http.MethodPost, taskPath(s.n, "comments"), s.C.Key, map[string]any{"path": "a.go", "line": 1, "text": "x"}); r.Status != http.StatusForbidden ||
		r.ErrorMessage() != "only a driver can do this" {
		t.Fatalf("a comment by a Watcher: status %d: %s", r.Status, r.Body)
	}
	var count int
	if err := s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_task_comments`).Scan(&count); err != nil || count != 3 {
		t.Fatalf("%d comments stored (%v), want the 3 accepted", count, err)
	}
}

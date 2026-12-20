package mentions_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// fixture is a NewShared server with task n of A, idle.
type fixture struct {
	*servertest.Sessions
	n int64
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{Sessions: servertest.NewShared(t, servertest.WithClock(servertest.NewClock()))}
	f.n = f.CreateTask(t, f.A.Key, "say 1")
	f.WaitState(t, f.n, "idle")
	return f
}

func (f *fixture) path(rest string) string { return fmt.Sprintf("/api/v1/tasks/%d%s", f.n, rest) }

// grant gives the member the role on the task as its owner A.
func (f *fixture) grant(t *testing.T, userID, role string) {
	t.Helper()
	if r := f.Do(t, http.MethodPut, f.path("/grants/"+userID), f.A.Key, map[string]any{"role": role}); r.Status != http.StatusOK {
		t.Fatalf("granting %s: status %d: %s", role, r.Status, r.Body)
	}
}

// post posts the body to the task's route as A, failing the test on
// anything but 201.
func (f *fixture) post(t *testing.T, rest string, body map[string]any) {
	t.Helper()
	if r := f.Do(t, http.MethodPost, f.path(rest), f.A.Key, body); r.Status != http.StatusCreated {
		t.Fatalf("POST %s: status %d: %s", rest, r.Status, r.Body)
	}
}

type userRef struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

// mention is an entry of the inbox's mentions section.
type mention struct {
	ID         string  `json:"id"`
	TaskNumber int64   `json:"task_number"`
	By         userRef `json:"by"`
	Kind       string  `json:"kind"`
	Excerpt    string  `json:"excerpt"`
	CreatedAt  string  `json:"created_at"`
}

// inbox is a member's inbox.
type inbox struct {
	NeedsYou []struct {
		ID       string `json:"id"`
		Text     string `json:"text"`
		Kind     string `json:"kind"`
		Question string `json:"question"`
	} `json:"needs_you"`
	Mentions []mention `json:"mentions"`
}

func (f *fixture) inbox(t *testing.T, key string) inbox {
	t.Helper()
	r := f.Do(t, http.MethodGet, "/api/v1/me/inbox", key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET /me/inbox: status %d: %s", r.Status, r.Body)
	}
	var in inbox
	r.JSON(t, &in)
	return in
}

// notification is what a member was told.
type notification struct{ Type, Title, Body, Link string }

// notified reads the notifications of the member, oldest first.
func (f *fixture) notified(t *testing.T, userID, typ string) []notification {
	t.Helper()
	rows, err := f.DB().SqlDB.Query(`SELECT e.type, e.title, e.body, e.link FROM outpost_notifications n
		JOIN outpost_notify_events e ON e.id = n.event_id WHERE n.user_id = ? AND e.type = ? ORDER BY n.created_at, n.rowid`, userID, typ)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []notification
	for rows.Next() {
		var n notification
		if err := rows.Scan(&n.Type, &n.Title, &n.Body, &n.Link); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

// mentionsOf counts the task's mentions of the member, delivered or not.
func (f *fixture) mentionsOf(t *testing.T, userID string) int {
	t.Helper()
	var n int
	if err := f.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_task_mentions WHERE user_id = ?`, userID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMentions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.grant(t, f.B.ID, "watcher")

	const text = "please look @b and @nobody"
	f.SendMessage(t, f.A.Key, f.n, text, "")
	in := f.inbox(t, f.B.Key)
	var rows, requests int
	if err := f.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_task_mentions`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || f.mentionsOf(t, f.B.ID) != 1 {
		t.Fatalf("the message made %d mentions, want b's alone", rows)
	}
	if err := f.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_asks WHERE source LIKE 'mention_grant:%'`).Scan(&requests); err != nil {
		t.Fatal(err)
	}
	if requests != 0 {
		t.Fatalf("@nobody made %d requests, want none", requests)
	}
	if len(in.Mentions) != 1 {
		t.Fatalf("b's mentions are %+v, want one", in.Mentions)
	}
	m := in.Mentions[0]
	if m.ID == "" || m.TaskNumber != f.n || m.By != (userRef{f.A.ID, "a"}) || m.Kind != "message" || m.Excerpt != text ||
		!servertest.MillisUTC.MatchString(m.CreatedAt) {
		t.Fatalf("b's mention: %+v", m)
	}
	want := notification{"mention", fmt.Sprintf("a mentioned you on task %d", f.n), text, fmt.Sprintf("/tasks/%d", f.n)}
	if got := f.notified(t, f.B.ID, "mention"); len(got) != 1 || got[0] != want {
		t.Fatalf("b's mention notifications are %+v, want %+v", got, want)
	}
	if r := f.Do(t, http.MethodDelete, "/api/v1/me/mentions/"+m.ID, f.C.Key, nil); r.Status != http.StatusNotFound {
		t.Fatalf("c removing b's mention: status %d: %s", r.Status, r.Body)
	}
	if r := f.Do(t, http.MethodDelete, "/api/v1/me/mentions/"+m.ID, f.B.Key, nil); r.Status != http.StatusNoContent {
		t.Fatalf("b removing the mention: status %d: %s", r.Status, r.Body)
	}
	if in := f.inbox(t, f.B.Key); len(in.Mentions) != 0 {
		t.Fatalf("b's mentions after the removal: %+v", in.Mentions)
	}

	// A comment is one mention, though it becomes a message too.
	f.post(t, "/comments", map[string]any{"path": "a.go", "line": 1, "text": "see @b"})
	if got := f.mentionsOf(t, f.B.ID); got != 2 {
		t.Fatalf("b was mentioned %d times after the comment, want 2", got)
	}
	if in := f.inbox(t, f.B.Key); len(in.Mentions) != 1 || in.Mentions[0].Kind != "comment" {
		t.Fatalf("b's mentions after the comment: %+v", in.Mentions)
	}

	// An address mentions nobody; two mentions in one text are one entry.
	f.post(t, "/notes", map[string]any{"text": "mail x@b.com"})
	twice := "@b first " + strings.Repeat("x", 150) + " then @b second"
	f.post(t, "/notes", map[string]any{"text": twice})
	in = f.inbox(t, f.B.Key)
	if got := f.mentionsOf(t, f.B.ID); got != 3 || len(in.Mentions) != 2 || in.Mentions[1].Kind != "note" ||
		in.Mentions[1].Excerpt != twice[:102]+"…" {
		t.Fatalf("b's mentions after the notes: %d, %+v, want the second excerpted at the first mention", got, in.Mentions)
	}

	// The excerpt runs 100 code points either side, cut with an ellipsis.
	before, after := strings.Repeat("é", 200)+" ", " "+strings.Repeat("y", 296)
	f.post(t, "/notes", map[string]any{"text": before + "@b" + after})
	in = f.inbox(t, f.B.Key)
	wantExcerpt := "…" + strings.Repeat("é", 99) + " @b " + strings.Repeat("y", 99) + "…"
	if last := in.Mentions[len(in.Mentions)-1]; last.Excerpt != wantExcerpt {
		t.Fatalf("the excerpt of a long text is %q, want %q", last.Excerpt, wantExcerpt)
	}
	if got := f.notified(t, f.B.ID, "mention"); len(got) != 4 || got[3].Body != wantExcerpt {
		t.Fatalf("b's mention notifications: %+v", got)
	}
}

// thread reads the task's thread as the key.
func (f *fixture) thread(t *testing.T, key string) []map[string]any {
	t.Helper()
	r := f.Do(t, http.MethodGet, f.path("/thread"), key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("the thread: status %d: %s", r.Status, r.Body)
	}
	var v struct {
		Entries []map[string]any `json:"entries"`
	}
	r.JSON(t, &v)
	return v.Entries
}

// mentionsIn are the usernames the thread's mention entries name.
func mentionsIn(entries []map[string]any) []string {
	var out []string
	for _, e := range entries {
		if e["type"] == "mention" {
			who, _ := e["mentioned"].(map[string]any)
			out = append(out, fmt.Sprint(who["username"]))
		}
	}
	return out
}

func TestMentions_NeedsAccess(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	answer := func(question, ans string) {
		t.Helper()
		var id string
		for _, a := range f.inbox(t, f.A.Key).NeedsYou {
			if a.Text == question {
				id = a.ID
			}
		}
		if id == "" {
			t.Fatalf("a's inbox lacks the request %q: %+v", question, f.inbox(t, f.A.Key).NeedsYou)
		}
		if r := f.Do(t, http.MethodPost, "/api/v1/requests/"+id+"/answer", f.A.Key, map[string]any{"answer": ans}); r.Status != http.StatusOK {
			t.Fatalf("answering %q %s: status %d: %s", question, ans, r.Status, r.Body)
		}
	}

	f.grant(t, f.B.ID, "driver")
	f.post(t, "/notes", map[string]any{"text": "ask @c about it"})
	// Only the owner grants: a Driver cannot answer for them here.
	for _, a := range f.inbox(t, f.A.Key).NeedsYou {
		if r := f.Do(t, http.MethodPost, "/api/v1/requests/"+a.ID+"/answer", f.B.Key, map[string]any{"answer": "yes"}); r.Status != http.StatusForbidden ||
			r.ErrorMessage() != "this request is addressed to a" {
			t.Fatalf("a Driver answering %q: status %d: %s", a.Text, r.Status, r.Body)
		}
	}
	if got := mentionsIn(f.thread(t, f.A.Key)); len(got) != 0 {
		t.Fatalf("the thread lists the pending mention: %v", got)
	}
	if in := f.inbox(t, f.C.Key); len(in.Mentions) != 0 {
		t.Fatalf("c was given the mention before the grant: %+v", in.Mentions)
	}
	answer(fmt.Sprintf("Grant c watch access to task %d?", f.n), "yes")
	r := f.Do(t, http.MethodGet, f.path("/access"), f.A.Key, nil)
	var access struct {
		Grants []struct {
			User userRef `json:"user"`
			Role string  `json:"role"`
		} `json:"grants"`
	}
	r.JSON(t, &access)
	granted := false
	for _, g := range access.Grants {
		granted = granted || (g.User.ID == f.C.ID && g.Role == "watcher")
	}
	if len(access.Grants) != 2 || !granted {
		t.Fatalf("the grants after yes: %s", r.Body)
	}
	if in := f.inbox(t, f.C.Key); len(in.Mentions) != 1 || in.Mentions[0].Kind != "note" || in.Mentions[0].Excerpt != "ask @c about it" {
		t.Fatalf("c's mentions after the grant: %+v", in.Mentions)
	}
	if got := f.notified(t, f.C.ID, "mention"); len(got) != 1 {
		t.Fatalf("c's mention notifications: %+v", got)
	}
	if got := mentionsIn(f.thread(t, f.C.Key)); len(got) != 1 || got[0] != "c" {
		t.Fatalf("the thread's mentions after the grant: %v", got)
	}

	f.post(t, "/notes", map[string]any{"text": "and @d too"})
	answer(fmt.Sprintf("Grant d watch access to task %d?", f.n), "no")
	if in := f.inbox(t, f.D.Key); len(in.Mentions) != 0 || len(f.notified(t, f.D.ID, "mention")) != 0 {
		t.Fatalf("d was given a refused mention: %+v", in.Mentions)
	}
	if r := f.Do(t, http.MethodGet, f.path(""), f.D.Key, nil); r.Status != http.StatusNotFound {
		t.Fatalf("d reads the task after the refusal: status %d", r.Status)
	}
	if got := mentionsIn(f.thread(t, f.A.Key)); len(got) != 1 {
		t.Fatalf("the thread lists the refused mention: %v", got)
	}

	// The answers sent the agent nothing.
	time.Sleep(300 * time.Millisecond)
	r = f.Do(t, http.MethodGet, f.path("/transcript")+"?limit=500", f.A.Key, nil)
	var p struct {
		Events []struct {
			Kind string          `json:"kind"`
			Data json.RawMessage `json:"data"`
		} `json:"events"`
	}
	r.JSON(t, &p)
	for _, e := range p.Events {
		if e.Kind == "user" && strings.Contains(string(e.Data), "Grant") {
			t.Fatalf("an answer reached the agent: %s", e.Data)
		}
	}
}

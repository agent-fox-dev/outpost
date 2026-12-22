package delegation_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// offerView is an offer as the API answers it.
type offerView struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Ref  int64  `json:"ref"`
	From struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	} `json:"from"`
	To struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	} `json:"to"`
	State     string `json:"state"`
	CreatedAt string `json:"created_at"`
}

// offer posts the offer of the work (tasks or items) n to the member as m.
func (f *fixture) offer(t *testing.T, m member, kind string, n int64, to string) *servertest.Response {
	t.Helper()
	return f.s.Do(t, http.MethodPost, path(kind, n, "offer"), m.Key, map[string]any{"to": to})
}

// offered posts the offer, failing the test on anything but 201, and
// answers it.
func (f *fixture) offered(t *testing.T, m member, kind string, n int64, to string) offerView {
	t.Helper()
	r := f.offer(t, m, kind, n, to)
	if r.Status != http.StatusCreated {
		t.Fatalf("offering %s %d to %s: %d %s", kind, n, to, r.Status, r.Body)
	}
	var v offerView
	r.JSON(t, &v)
	return v
}

// inboxRequest is a request of the member's inbox.
type inboxRequest struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	TaskNumber int64  `json:"task_number"`
	ItemRef    string `json:"item_ref"`
	Kind       string `json:"kind"`
	Text       string `json:"text"`
}

// needsYou are the open requests of the member's inbox.
func (f *fixture) needsYou(t *testing.T, m member) []inboxRequest {
	t.Helper()
	r := f.s.Do(t, http.MethodGet, "/api/v1/me/inbox", m.Key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("inbox of %s: %d %s", m.Name, r.Status, r.Body)
	}
	var v struct {
		NeedsYou []inboxRequest `json:"needs_you"`
	}
	r.JSON(t, &v)
	var out []inboxRequest
	for _, e := range v.NeedsYou {
		if e.Type == "request" {
			out = append(out, e)
		}
	}
	return out
}

// requestOf answers the id of the offer's request.
func (f *fixture) requestOf(t *testing.T, offerID string) string {
	t.Helper()
	return f.text(t, `SELECT request_id FROM outpost_offers WHERE id = ?`, offerID)
}

// answer answers the request as the member.
func (f *fixture) answer(t *testing.T, m member, requestID, answer string) {
	t.Helper()
	if r := f.s.Do(t, http.MethodPost, path("requests", requestID, "answer"), m.Key, map[string]any{"answer": answer}); r.Status != http.StatusOK {
		t.Fatalf("%s answering %s: %d %s", m.Name, answer, r.Status, r.Body)
	}
}

// offerState is the state of the offer.
func (f *fixture) offerState(t *testing.T, id string) string {
	t.Helper()
	return f.text(t, `SELECT state FROM outpost_offers WHERE id = ?`, id)
}

// ownerOf is the username of the owner of task or item n.
func (f *fixture) ownerOf(t *testing.T, kind string, n int64) string {
	t.Helper()
	table := map[string]string{"tasks": "outpost_tasks", "items": "outpost_items"}[kind]
	return f.text(t, `SELECT u.username FROM `+table+` x JOIN users u ON u.id = x.owner_id WHERE x.number = ?`, n)
}

// sessionToken reads the session token of task n's running session.
func (f *fixture) sessionToken(t *testing.T, n int64) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.eng.VolumeDir(tasks.ContainerName(n)), "home", ".outpost", "token"))
	if err != nil {
		t.Fatalf("task %d's session token: %v", n, err)
	}
	return strings.TrimSpace(string(b))
}

func TestOffer_Create(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	v := f.offered(t, f.a, "tasks", f.task1, "b")
	if v.ID == "" || v.Kind != "task" || v.Ref != f.task1 || v.From.ID != f.a.ID || v.From.Username != "a" ||
		v.To.ID != f.b.ID || v.To.Username != "b" || v.State != "open" || v.CreatedAt == "" {
		t.Fatalf("the offer %+v, want task %d from a to b, open", v, f.task1)
	}
	iv := f.offered(t, f.a, "items", f.item1, "b")
	if iv.Kind != "item" || iv.Ref != f.item1 || iv.State != "open" {
		t.Fatalf("the item's offer %+v, want item %d, open", iv, f.item1)
	}
	got := f.needsYou(t, f.b)
	want := []string{fmt.Sprintf("Accept task %d 'say 1' from a?", f.task1), fmt.Sprintf("Accept item %d 'Item one' from a?", f.item1)}
	// Both are asked at the fixed clock's time: their order is not given.
	var texts []string
	for _, r := range got {
		texts = append(texts, r.Text)
		if r.Kind != "confirm" {
			t.Fatalf("the offer's request %+v is not a confirm", r)
		}
		if strings.HasPrefix(r.Text, "Accept item") && r.ItemRef != fmt.Sprint(f.item1) {
			t.Fatalf("the item's request %+v does not name item %d", r, f.item1)
		}
	}
	slices.Sort(texts)
	slices.Sort(want)
	if !slices.Equal(texts, want) {
		t.Fatalf("b's inbox holds %q, want %q", texts, want)
	}
	if source := f.text(t, `SELECT source FROM outpost_asks WHERE id = ?`, f.requestOf(t, v.ID)); source != "offer:"+v.ID {
		t.Fatalf("the request's source is %q, want offer:%s", source, v.ID)
	}
	if got := f.auditActions(t, "offer.create"); len(got) != 2 {
		t.Fatalf("audit holds %v, want offer.create twice", got)
	}
}

func TestOffer_Rejects(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if r := f.s.Do(t, http.MethodPut, path("tasks", f.task1, "grants", "b"), f.a.Key, map[string]any{"role": "driver"}); r.Status != http.StatusOK {
		t.Fatalf("granting b driver: %d %s", r.Status, r.Body)
	}
	if r := f.s.Do(t, http.MethodDelete, path("team", "members", f.c.ID), f.admin.Key, nil); r.Status/100 != 2 {
		t.Fatalf("removing c: %d %s", r.Status, r.Body)
	}
	first := f.offered(t, f.a, "tasks", f.task1, "b")
	offers := f.count(t, `SELECT COUNT(*) FROM outpost_offers`)
	requests := f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE type = 'request'`)
	if r := f.s.Do(t, http.MethodPost, path("tasks", f.task2, "archive"), f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("archiving task 2: %d %s", r.Status, r.Body)
	}

	wantError(t, f.offer(t, f.a, "tasks", f.task1, "a"), http.StatusBadRequest, "cannot offer to yourself")
	wantError(t, f.offer(t, f.a, "tasks", f.task1, "nobody"), http.StatusBadRequest, "member not found")
	wantError(t, f.offer(t, f.a, "tasks", f.task1, "c"), http.StatusBadRequest, "member not found")
	wantError(t, f.offer(t, f.a, "tasks", f.task1, "c"), http.StatusBadRequest, "member not found")
	wantError(t, f.offer(t, f.a, "tasks", f.task1, "admin"), http.StatusConflict, "an offer is already open")
	wantError(t, f.offer(t, f.b, "tasks", f.task1, "admin"), http.StatusForbidden, "only the owner can change this")
	wantError(t, f.offer(t, f.a, "tasks", f.task2, "b"), http.StatusConflict, "task is archived")
	wantError(t, f.offer(t, f.a, "items", f.item1, "a"), http.StatusBadRequest, "cannot offer to yourself")
	wantError(t, f.offer(t, f.b, "items", f.item1, "admin"), http.StatusForbidden, "only the owner can change this")

	// A session may not give its own task away, nor reach another's.
	token := f.sessionToken(t, f.task1)
	wantError(t, f.s.Do(t, http.MethodPost, path("tasks", f.task1, "offer"), token, map[string]any{"to": "b"}),
		http.StatusForbidden, "a session cannot do this")
	wantError(t, f.s.Do(t, http.MethodPatch, path("tasks", f.task1), token, map[string]any{"owner": "b"}),
		http.StatusForbidden, "a session cannot do this")
	limited := fmt.Sprintf("this token is limited to task %d", f.task1)
	wantError(t, f.s.Do(t, http.MethodPost, path("offers", first.ID, "withdraw"), token, nil), http.StatusForbidden, limited)
	wantError(t, f.s.Do(t, http.MethodPost, path("items", f.item1, "offer"), token, map[string]any{"to": "b"}), http.StatusForbidden, limited)

	if got := f.count(t, `SELECT COUNT(*) FROM outpost_offers`); got != offers {
		t.Fatalf("%d offers after the refusals, want %d", got, offers)
	}
	if got := f.count(t, `SELECT COUNT(*) FROM outpost_asks WHERE type = 'request'`); got != requests {
		t.Fatalf("%d requests after the refusals, want %d", got, requests)
	}

	// A declined offer, and a withdrawn one, allow a new offer.
	f.answer(t, f.b, f.requestOf(t, first.ID), "no")
	second := f.offered(t, f.a, "tasks", f.task1, "b")
	if r := f.s.Do(t, http.MethodPost, path("offers", second.ID, "withdraw"), f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("withdrawing: %d %s", r.Status, r.Body)
	}
	f.offered(t, f.a, "tasks", f.task1, "b")
}

func TestOffer_Accept(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.s.SetSecret(t, f.a.Key, "/api/v1/me/secrets", "SECRET_A", "a-secret")
	f.s.SetSecret(t, f.b.Key, "/api/v1/me/secrets", "SECRET_B", "b-secret")
	// Children of task 1 and of item 1: open ones, one already offered,
	// one of another owner, and archived, done and abandoned ones.
	child := f.createTask(t, f.a, map[string]any{"workspace": "w", "prompt": "child", "mode": "auto"})
	offeredChild := f.createTask(t, f.a, map[string]any{"workspace": "w", "prompt": "offered child", "mode": "auto"})
	othersChild := f.createTask(t, f.a, map[string]any{"workspace": "w", "prompt": "c's child", "mode": "auto"})
	f.exec(t, `UPDATE outpost_tasks SET owner_id = ? WHERE number = ?`, f.c.ID, othersChild)
	archivedChild := f.createTask(t, f.a, map[string]any{"workspace": "w", "prompt": "archived child", "mode": "auto"})
	childItem := f.createItem(t, f.a, map[string]any{"workspace": "s", "kind": "change", "title": "Child item", "text": "x", "plan": false})
	doneItem := f.createItem(t, f.a, map[string]any{"workspace": "s", "kind": "change", "title": "Done item", "text": "x", "plan": false})
	abandonedItem := f.createItem(t, f.a, map[string]any{"workspace": "s", "kind": "change", "title": "Abandoned item", "text": "x", "plan": false})
	splitItem := f.createItem(t, f.a, map[string]any{"workspace": "s", "kind": "change", "title": "Split item", "text": "x", "plan": false})
	for _, n := range []int64{child, offeredChild, othersChild, archivedChild} {
		f.exec(t, `UPDATE outpost_tasks SET parent_kind = 'task', parent = ? WHERE number = ?`, f.task1, n)
	}
	for _, n := range []int64{childItem, doneItem, abandonedItem} {
		f.exec(t, `UPDATE outpost_items SET parent_kind = 'task', parent = ? WHERE number = ?`, f.task1, n)
	}
	f.exec(t, `UPDATE outpost_items SET parent_kind = 'item', parent = ? WHERE number = ?`, f.item1, splitItem)
	f.exec(t, `UPDATE outpost_tasks SET archived_at = '2026-01-01T00:00:00.000Z' WHERE number = ?`, archivedChild)
	f.exec(t, `UPDATE outpost_items SET state = 'done' WHERE number = ?`, doneItem)
	f.exec(t, `UPDATE outpost_items SET state = 'abandoned' WHERE number = ?`, abandonedItem)
	f.offered(t, f.a, "tasks", offeredChild, "admin")
	// An open request of task 1 to its owner.
	f.exec(t, `INSERT INTO outpost_asks (id, type, task_number, kind, text, options, to_id, state, created_at)
		VALUES ('req-a', 'request', ?, 'question', 'Which?', '[]', ?, 'open', '2026-01-01T00:00:00.000Z')`, f.task1, f.a.ID)

	o := f.offered(t, f.a, "tasks", f.task1, "b")
	f.answer(t, f.b, f.requestOf(t, o.ID), "yes")
	if got := f.ownerOf(t, "tasks", f.task1); got != "b" {
		t.Fatalf("task %d is owned by %s after b's yes, want b", f.task1, got)
	}
	if got := f.offerState(t, o.ID); got != "accepted" {
		t.Fatalf("the offer is %s, want accepted", got)
	}
	role, err := tasks.Role(context.Background(), f.s.DB().SqlDB, f.task1, f.a.ID)
	if err != nil || role != tasks.RoleDriver {
		t.Fatalf("a's role on task %d is %q (%v), want driver", f.task1, role, err)
	}
	if to := f.text(t, `SELECT to_id FROM outpost_asks WHERE id = 'req-a'`); to != f.b.ID {
		t.Fatalf("task %d's open request is addressed to %s, want b", f.task1, to)
	}
	// The children offered: the open child task and item, to b.
	offeredTo := func(kind string, n int64) int {
		return f.count(t, `SELECT COUNT(*) FROM outpost_offers WHERE kind = ? AND ref = ? AND to_id = ? AND state = 'open'`, kind, n, f.b.ID)
	}
	if offeredTo("task", child) != 1 || offeredTo("item", childItem) != 1 {
		t.Fatalf("the open children %d and item %d were not offered to b", child, childItem)
	}
	for _, n := range []int64{offeredChild, othersChild, archivedChild} {
		if offeredTo("task", n) != 0 {
			t.Fatalf("child task %d was offered to b", n)
		}
	}
	for _, n := range []int64{doneItem, abandonedItem} {
		if offeredTo("item", n) != 0 {
			t.Fatalf("child item %d was offered to b", n)
		}
	}
	if got := f.auditActions(t, "offer.create", "offer.accept", "task.grant"); !slices.Equal(got,
		[]string{"offer.create", "offer.create", "task.grant", "offer.create", "offer.create", "offer.accept"}) {
		t.Fatalf("audit holds %v, want the two offers, the grant, an offer per open child and the accept", got)
	}

	// The next turn runs on b's account and secrets, the agent restarted
	// with --resume, committing as b.
	before := len(f.agentExecs(f.task1))
	if r := f.s.Do(t, http.MethodPost, path("tasks", f.task1, "messages"), f.b.Key, map[string]any{"text": "go on"}); r.Status/100 != 2 {
		t.Fatalf("b's message: %d %s", r.Status, r.Body)
	}
	eventually(t, "b's turn", func() bool { return len(f.agentExecs(f.task1)) > before })
	f.waitTask(t, f.task1, "idle")
	execs := f.agentExecs(f.task1)
	last := execs[len(execs)-1]
	if !slices.Contains(last.Cmd, "--resume") || last.Env["SECRET_B"] != "b-secret" || last.Env["SECRET_A"] != "" {
		t.Fatalf("the turn after the accept ran %q with SECRET_B %q and SECRET_A %q", last.Cmd, last.Env["SECRET_B"], last.Env["SECRET_A"])
	}
	if got, _ := f.s.Tasks().Credential(context.Background(), f.task1, "ANTHROPIC_API_KEY"); got != servertest.AccountCredential("b-key") {
		t.Fatalf("the turn after the accept answered the credential %q, want b's", got)
	}
	if names, emails := f.gitConfigs(f.task1, "user.name"), f.gitConfigs(f.task1, "user.email"); len(names) == 0 ||
		names[len(names)-1] != "b" || emails[len(emails)-1] != "b@example.com" {
		t.Fatalf("git config user.name %v user.email %v, want b's last", names, emails)
	}

	// An item's accept: its owner, and its split child offered.
	io := f.offered(t, f.a, "items", f.item1, "b")
	f.answer(t, f.b, f.requestOf(t, io.ID), "yes")
	if got := f.ownerOf(t, "items", f.item1); got != "b" || offeredTo("item", splitItem) != 1 {
		t.Fatalf("item %d is owned by %s, split child offered %d times; want b and once", f.item1, got, offeredTo("item", splitItem))
	}
}

func TestOffer_AcceptNotApplied(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.exec(t, `CREATE TRIGGER no_accept BEFORE INSERT ON outpost_audit WHEN NEW.action = 'offer.accept'
		BEGIN SELECT RAISE(ABORT, 'no accept'); END`)
	o := f.offered(t, f.a, "tasks", f.task1, "b")
	first := f.requestOf(t, o.ID)
	f.answer(t, f.b, first, "yes")
	if got := f.ownerOf(t, "tasks", f.task1); got != "a" || f.offerState(t, o.ID) != "open" {
		t.Fatalf("after a failed accept task %d is owned by %s and the offer %s, want a and open", f.task1, got, f.offerState(t, o.ID))
	}
	again := f.requestOf(t, o.ID)
	if again == first {
		t.Fatal("no new request after the failed accept")
	}
	if text := f.text(t, `SELECT text FROM outpost_asks WHERE id = ? AND state = 'open' AND to_id = ? AND kind = 'confirm'`, again, f.b.ID); text != "the offer was not applied; answer again" {
		t.Fatalf("the new request says %q", text)
	}
}

func TestOffer_DeclineWithdraw(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	o := f.offered(t, f.a, "tasks", f.task1, "b")
	f.answer(t, f.b, f.requestOf(t, o.ID), "no")
	if f.offerState(t, o.ID) != "declined" || f.ownerOf(t, "tasks", f.task1) != "a" {
		t.Fatalf("after b's no the offer is %s and the owner %s", f.offerState(t, o.ID), f.ownerOf(t, "tasks", f.task1))
	}
	if c := f.count(t, `SELECT COUNT(*) FROM outpost_notifications n JOIN outpost_notify_events e ON e.id = n.event_id
		WHERE n.user_id = ? AND e.type = 'answer'`, f.a.ID); c != 1 {
		t.Fatalf("a has %d answer notifications, want 1", c)
	}
	wantError(t, f.s.Do(t, http.MethodPost, path("offers", o.ID, "withdraw"), f.a.Key, nil), http.StatusConflict, "offer is declined")

	// The owner withdraws an open offer; the receiver and a Driver may not.
	if r := f.s.Do(t, http.MethodPut, path("tasks", f.task1, "grants", "c"), f.a.Key, map[string]any{"role": "driver"}); r.Status != http.StatusOK {
		t.Fatalf("granting c driver: %d %s", r.Status, r.Body)
	}
	o = f.offered(t, f.a, "tasks", f.task1, "b")
	wantError(t, f.s.Do(t, http.MethodPost, path("offers", o.ID, "withdraw"), f.b.Key, nil), http.StatusForbidden, "only the owner can change this")
	wantError(t, f.s.Do(t, http.MethodPost, path("offers", o.ID, "withdraw"), f.c.Key, nil), http.StatusForbidden, "only the owner can change this")
	r := f.s.Do(t, http.MethodPost, path("offers", o.ID, "withdraw"), f.a.Key, nil)
	var v offerView
	r.JSON(t, &v)
	if r.Status != http.StatusOK || v.State != "withdrawn" {
		t.Fatalf("withdrawing: %d %s", r.Status, r.Body)
	}
	if state := f.text(t, `SELECT state FROM outpost_asks WHERE id = ?`, f.requestOf(t, o.ID)); state != "cancelled" {
		t.Fatalf("the withdrawn offer's request is %s, want cancelled", state)
	}

	// Archiving a task, or abandoning an item, withdraws its open offer.
	o = f.offered(t, f.a, "tasks", f.task1, "b")
	if r := f.s.Do(t, http.MethodPost, path("tasks", f.task1, "archive"), f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("archiving: %d %s", r.Status, r.Body)
	}
	io := f.offered(t, f.a, "items", f.item1, "b")
	if r := f.s.Do(t, http.MethodPost, path("items", f.item1, "abandon"), f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("abandoning: %d %s", r.Status, r.Body)
	}
	for _, id := range []string{o.ID, io.ID} {
		if f.offerState(t, id) != "withdrawn" || f.text(t, `SELECT state FROM outpost_asks WHERE id = ?`, f.requestOf(t, id)) != "cancelled" {
			t.Fatalf("offer %s is %s after its work ended, want withdrawn with its request cancelled", id, f.offerState(t, id))
		}
	}
	if got := f.auditActions(t, "offer.decline", "offer.withdraw"); !slices.Equal(got, []string{"offer.decline", "offer.withdraw", "offer.withdraw", "offer.withdraw"}) {
		t.Fatalf("audit holds %v", got)
	}
}

func TestOffer_AcceptCodex(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.s.ConnectAccount(t, f.a.Key, "codex", "api_key", "a-cx")
	f.s.ConnectAccount(t, f.b.Key, "codex", "api_key", "b-cx")
	f.s.SetSecret(t, f.a.Key, "/api/v1/me/secrets", "SECRET_A", "a-secret")
	f.s.SetSecret(t, f.b.Key, "/api/v1/me/secrets", "SECRET_B", "b-secret")
	n := f.createTask(t, f.a, map[string]any{"workspace": "w", "prompt": "say 1", "mode": "full", "agent": "codex", "model": "gpt-5"})
	f.waitTask(t, n, "idle")
	o := f.offered(t, f.a, "tasks", n, "b")
	f.answer(t, f.b, f.requestOf(t, o.ID), "yes")

	before := len(f.agentExecs(n))
	if r := f.s.Do(t, http.MethodPost, path("tasks", n, "messages"), f.b.Key, map[string]any{"text": "go on"}); r.Status/100 != 2 {
		t.Fatalf("b's message: %d %s", r.Status, r.Body)
	}
	eventually(t, "b's turn", func() bool { return len(f.agentExecs(n)) > before })
	f.waitTask(t, n, "idle")
	execs := f.agentExecs(n)
	last := execs[len(execs)-1]
	if last.Env["SECRET_B"] != "b-secret" || last.Env["SECRET_A"] != "" {
		t.Fatalf("the codex turn after the accept ran with SECRET_B %q and SECRET_A %q", last.Env["SECRET_B"], last.Env["SECRET_A"])
	}
	if got, _ := f.s.Tasks().Credential(context.Background(), n, "OPENAI_API_KEY"); got != servertest.AccountCredential("b-cx") {
		t.Fatalf("the codex turn after the accept answered the credential %q, want b's", got)
	}
}

func TestOffer_SurvivesTakeover(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	o := f.offered(t, f.a, "items", f.item1, "b")
	if r := f.s.Do(t, http.MethodPost, path("items", f.item1, "takeover"), f.a.Key, nil); r.Status != http.StatusOK {
		t.Fatalf("taking item %d over: %d %s", f.item1, r.Status, r.Body)
	}
	if state := f.offerState(t, o.ID); state != "open" {
		t.Fatalf("the offer is %s after the takeover, want open", state)
	}
	f.answer(t, f.b, f.requestOf(t, o.ID), "yes")
	if owner := f.ownerOf(t, "items", f.item1); owner != "b" {
		t.Fatalf("item %d is owned by %s after b's yes, want b", f.item1, owner)
	}
}

package delegation_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// removeMember removes the member from the team as the Admin.
func (f *fixture) removeMember(t *testing.T, m member) {
	t.Helper()
	if r := f.s.Do(t, http.MethodDelete, path("team", "members", m.ID), f.admin.Key, nil); r.Status/100 != 2 {
		t.Fatalf("removing %s: %d %s", m.Name, r.Status, r.Body)
	}
}

// auditEntry is one entry of the audit log.
type auditEntry struct {
	actorKind, actorID, subjectKind, subjectID, details string
}

// auditOf are the audit entries of the action, oldest first.
func (f *fixture) auditOf(t *testing.T, action string) []auditEntry {
	t.Helper()
	rows, err := f.s.DB().SqlDB.Query(`SELECT actor_kind, actor_id, subject_kind, subject_id, details FROM outpost_audit
		WHERE action = ? ORDER BY id`, action)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []auditEntry
	for rows.Next() {
		var e auditEntry
		if err := rows.Scan(&e.actorKind, &e.actorID, &e.subjectKind, &e.subjectID, &e.details); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

// reassign sends PATCH /tasks/:n {owner} as m.
func (f *fixture) reassign(t *testing.T, m member, n int64, owner string) *servertest.Response {
	t.Helper()
	return f.s.Do(t, http.MethodPatch, path("tasks", n), m.Key, map[string]any{"owner": owner})
}

func TestReassign(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.s.SetSecret(t, f.a.Key, "/api/v1/me/secrets", "SECRET_A", "a-secret")
	f.s.SetSecret(t, f.b.Key, "/api/v1/me/secrets", "SECRET_B", "b-secret")
	f.removeMember(t, f.a)

	r := f.reassign(t, f.admin, f.task1, "b")
	var v struct {
		Owner string `json:"owner"`
	}
	r.JSON(t, &v)
	if r.Status != http.StatusOK || v.Owner != f.b.ID {
		t.Fatalf("reassigning task %d to b: %d %s", f.task1, r.Status, r.Body)
	}
	got := f.auditOf(t, "task.reassign")
	want := fmt.Sprintf(`{"from":%q,"to":%q}`, f.a.ID, f.b.ID)
	if len(got) != 1 || got[0].actorKind != "member" || got[0].actorID != f.admin.ID || got[0].subjectKind != "task" ||
		got[0].subjectID != fmt.Sprint(f.task1) || got[0].details != want {
		t.Fatalf("audit holds %+v, want task.reassign of task %d by the Admin with %s", got, f.task1, want)
	}

	// The next turn, an outpost message as a check-in falling due sends,
	// runs on b's account and secrets, the agent restarted with --resume.
	before := len(f.agentExecs(f.task1))
	if err := f.s.Tasks().SendSystem(context.Background(), f.task1, "check in", "a check-in"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the check-in's turn", func() bool { return len(f.agentExecs(f.task1)) > before })
	f.waitTask(t, f.task1, "idle")
	execs := f.agentExecs(f.task1)
	last := execs[len(execs)-1]
	if !slices.Contains(last.Cmd, "--resume") || last.Env["SECRET_B"] != "b-secret" || last.Env["SECRET_A"] != "" {
		t.Fatalf("the turn after the reassign ran %q with SECRET_B %q and SECRET_A %q", last.Cmd, last.Env["SECRET_B"], last.Env["SECRET_A"])
	}
	if got, _ := f.s.Tasks().Credential(context.Background(), f.task1, "ANTHROPIC_API_KEY"); got != servertest.AccountCredential("b-key") {
		t.Fatalf("the turn after the reassign answered the credential %q, want b's", got)
	}
	// The agent's session token is the new owner's: a's went with a.
	if r := f.s.Do(t, http.MethodGet, path("tasks", f.task1), f.sessionToken(t, f.task1), nil); r.Status != http.StatusOK {
		t.Fatalf("the session token after the reassign answers %d %s, want 200", r.Status, r.Body)
	}

	// A removed member is no owner to give.
	wantError(t, f.reassign(t, f.admin, f.task2, "a"), http.StatusBadRequest, "member not found")

	// An item reassigned is audited too.
	if r := f.s.Do(t, http.MethodPatch, path("items", f.item1), f.admin.Key, map[string]any{"owner": "b"}); r.Status != http.StatusOK {
		t.Fatalf("reassigning item %d: %d %s", f.item1, r.Status, r.Body)
	}
	got = f.auditOf(t, "item.reassign")
	if len(got) != 1 || got[0].actorID != f.admin.ID || got[0].subjectKind != "item" || got[0].subjectID != fmt.Sprint(f.item1) ||
		got[0].details != want {
		t.Fatalf("audit holds %+v, want item.reassign of item %d by the Admin with %s", got, f.item1, want)
	}
}

func TestReassign_Rejects(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	audits := func() int { return f.count(t, `SELECT COUNT(*) FROM outpost_audit`) }
	unchanged := func(name string, before int) {
		t.Helper()
		if got := f.ownerOf(t, "tasks", f.task1); got != "a" {
			t.Fatalf("%s: task %d is owned by %s, want a", name, f.task1, got)
		}
		if got := audits(); got != before {
			t.Fatalf("%s: %d audit entries, want %d", name, got, before)
		}
	}

	before := audits()
	wantError(t, f.reassign(t, f.b, f.task1, "c"), http.StatusForbidden, "only an Admin can reassign")
	unchanged("as b", before)

	// A turn running and its owner a member: the membership is checked
	// first.
	if r := f.s.Do(t, http.MethodPost, path("tasks", f.task1, "messages"), f.a.Key, map[string]any{"text": "sleep 3"}); r.Status/100 != 2 {
		t.Fatalf("a's message: %d %s", r.Status, r.Body)
	}
	f.waitTask(t, f.task1, "working")
	wantError(t, f.reassign(t, f.admin, f.task1, "b"), http.StatusConflict, "the owner is still a member; offer it instead")
	unchanged("owner a member", before)

	f.removeMember(t, f.a)
	before = audits()
	wantError(t, f.reassign(t, f.admin, f.task1, "b"), http.StatusConflict, "task is running")
	unchanged("a turn running", before)
	f.waitTask(t, f.task1, "idle")
	f.exec(t, `UPDATE outpost_tasks SET state = 'starting' WHERE number = ?`, f.task1)
	wantError(t, f.reassign(t, f.admin, f.task1, "b"), http.StatusConflict, "task is running")
	unchanged("a session starting", before)
	f.exec(t, `UPDATE outpost_tasks SET state = 'idle' WHERE number = ?`, f.task1)

	// A member without an account may take it: their next turn asks for
	// one.
	if r := f.reassign(t, f.admin, f.task1, "c"); r.Status != http.StatusOK {
		t.Fatalf("reassigning to c: %d %s", r.Status, r.Body)
	}
	if got := f.ownerOf(t, "tasks", f.task1); got != "c" {
		t.Fatalf("task %d is owned by %s, want c", f.task1, got)
	}
}

func TestReassign_WithdrawsOffers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	taskOffer := f.offered(t, f.a, "tasks", f.task1, "b")
	itemOffer := f.offered(t, f.a, "items", f.item1, "b")
	f.removeMember(t, f.a)

	if r := f.reassign(t, f.admin, f.task1, "c"); r.Status != http.StatusOK {
		t.Fatalf("reassigning task %d: %d %s", f.task1, r.Status, r.Body)
	}
	if r := f.s.Do(t, http.MethodPatch, path("items", f.item1), f.admin.Key, map[string]any{"owner": "c"}); r.Status != http.StatusOK {
		t.Fatalf("reassigning item %d: %d %s", f.item1, r.Status, r.Body)
	}
	// b's yes after the reassign changes nothing.
	for _, o := range []offerView{taskOffer, itemOffer} {
		_ = f.s.Do(t, http.MethodPost, path("requests", f.requestOf(t, o.ID), "answer"), f.b.Key, map[string]any{"answer": "yes"})
		if state := f.offerState(t, o.ID); state != "withdrawn" {
			t.Fatalf("the offer of %s %d is %s after the reassign, want withdrawn", o.Kind, o.Ref, state)
		}
	}
	if task, item := f.ownerOf(t, "tasks", f.task1), f.ownerOf(t, "items", f.item1); task != "c" || item != "c" {
		t.Fatalf("after b's yes task %d is owned by %s and item %d by %s, want c", f.task1, task, f.item1, item)
	}
	withdrawn := f.auditOf(t, "offer.withdraw")
	if len(withdrawn) != 2 || withdrawn[0].actorID != f.admin.ID || withdrawn[1].actorID != f.admin.ID {
		t.Fatalf("audit holds the withdrawals %+v, want two by the Admin", withdrawn)
	}
}

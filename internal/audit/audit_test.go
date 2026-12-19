package audit_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/audit"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// entry is one audit entry as GET /team/audit answers it.
type entry struct {
	ID    int64  `json:"id"`
	At    string `json:"at"`
	Actor struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	} `json:"actor"`
	Action  string `json:"action"`
	Subject struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	} `json:"subject"`
	Details map[string]any `json:"details"`
}

// page is an answer of GET /team/audit; raw holds each entry as it was
// sent.
type page struct {
	entries    []entry
	raw        []json.RawMessage
	nextBefore *int64
}

func (p page) ids() []int64 {
	out := []int64{}
	for _, e := range p.entries {
		out = append(out, e.ID)
	}
	return out
}

// readAudit reads the audit log with the query through the credential and
// fails the test unless it answers 200 with entries and next_before.
func readAudit(t *testing.T, s *servertest.Server, credential, query string) page {
	t.Helper()
	path := "/api/v1/team/audit"
	if query != "" {
		path += "?" + query
	}
	r := s.Do(t, http.MethodGet, path, credential, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET %s: status %d: %s", path, r.Status, r.Body)
	}
	var body map[string]json.RawMessage
	r.JSON(t, &body)
	rawEntries, ok := body["entries"]
	if !ok {
		t.Fatalf("GET %s: no entries in %s", path, r.Body)
	}
	rawNext, ok := body["next_before"]
	if !ok {
		t.Fatalf("GET %s: no next_before in %s", path, r.Body)
	}
	var p page
	if err := json.Unmarshal(rawEntries, &p.raw); err != nil || p.raw == nil {
		t.Fatalf("GET %s: entries is not an array: %s", path, r.Body)
	}
	if err := json.Unmarshal(rawEntries, &p.entries); err != nil {
		t.Fatalf("GET %s: decoding entries: %v", path, err)
	}
	if err := json.Unmarshal(rawNext, &p.nextBefore); err != nil {
		t.Fatalf("GET %s: next_before is neither an id nor null: %s", path, r.Body)
	}
	return p
}

func countEntries(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM outpost_audit`).Scan(&n); err != nil {
		t.Fatalf("counting the audit entries: %v", err)
	}
	return n
}

// databaseFile opens the server's database file on a connection of its own.
func databaseFile(t *testing.T, s *servertest.Server) *sql.DB {
	t.Helper()
	var seq int
	var name, path string
	if err := s.DB().SqlDB.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// wantEntry is the entry a change must leave.
type wantEntry struct {
	action, subjectKind, subjectID string
	actorKind, actorID             string
	details                        map[string]any
}

// step is a prepared change: perform makes it, and want gives the entry it
// leaves from the answer.
type step struct {
	perform func(t *testing.T) *servertest.Response
	status  int
	want    func(t *testing.T, r *servertest.Response) wantEntry
}

func idOf(t *testing.T, r *servertest.Response) string {
	t.Helper()
	var a struct {
		ID string `json:"id"`
	}
	r.JSON(t, &a)
	if a.ID == "" {
		t.Fatalf("no id in %s", r.Body)
	}
	return a.ID
}

// change is an audited change; prepare sets up what it needs and returns
// the step that makes it.
type change struct {
	name    string
	prepare func(t *testing.T) step
}

// changes is a server with an Admin and a member who make the audited
// changes, and every credential, secret value and invite token they sent,
// none of which an entry may hold.
type changes struct {
	s                   *servertest.Server
	adminID, adminKey   string
	memberID, memberKey string
	values              []string
	seq                 int
}

func newChanges(t *testing.T, s *servertest.Server) *changes {
	t.Helper()
	f := &changes{s: s}
	f.adminID, f.adminKey = s.AdminKey(t)
	f.memberID, f.memberKey = s.MakeMember(t, "ann")
	return f
}

func (f *changes) unique(prefix string) string {
	f.seq++
	return fmt.Sprintf("%s-%d-%d", prefix, f.seq, time.Now().UnixNano())
}

// value is a new value that is sent and must never be in an entry.
func (f *changes) value(prefix string) string {
	v := f.unique(prefix)
	f.values = append(f.values, v)
	return v
}

func (f *changes) secretName() string {
	f.seq++
	return fmt.Sprintf("AUDITED_%d", f.seq)
}

func (f *changes) mustDo(t *testing.T, method, path, credential string, body any, status int) *servertest.Response {
	t.Helper()
	r := f.s.Do(t, method, path, credential, body)
	if r.Status != status {
		t.Fatalf("%s %s: status %d, want %d: %s", method, path, r.Status, status, r.Body)
	}
	return r
}

func (f *changes) byAdmin(action, kind, id string, details map[string]any) wantEntry {
	return wantEntry{action, kind, id, "member", f.adminID, details}
}

// call is a step that sends one request and leaves an entry known
// beforehand.
func (f *changes) call(method, path, credential string, body any, status int, want wantEntry) step {
	return step{
		perform: func(t *testing.T) *servertest.Response { return f.s.Do(t, method, path, credential, body) },
		status:  status,
		want:    func(*testing.T, *servertest.Response) wantEntry { return want },
	}
}

// all is every audited change.
func (f *changes) all() []change {
	return slices.Concat(f.inviteChanges(), f.memberChanges(), f.teamKeyChanges(), f.secretChanges())
}

func (f *changes) inviteChanges() []change {
	s := f.s
	create := func(credential, role string, want func(id string) wantEntry) func(t *testing.T) step {
		return func(t *testing.T) step {
			return step{
				perform: func(t *testing.T) *servertest.Response {
					return s.Do(t, http.MethodPost, "/api/v1/team/invites", credential, map[string]any{"role": role})
				},
				status: http.StatusCreated,
				want: func(t *testing.T, r *servertest.Response) wantEntry {
					var inv servertest.Invite
					r.JSON(t, &inv)
					f.values = append(f.values, inv.Token)
					return want(inv.ID)
				},
			}
		}
	}
	return []change{
		{"create an invite with the admin token", create(s.AdminToken, "member", func(id string) wantEntry {
			return wantEntry{"invite.create", "invite", id, "admin_token", "", nil}
		})},
		{"create an invite with an Admin's key", create(f.adminKey, "admin", func(id string) wantEntry {
			return f.byAdmin("invite.create", "invite", id, nil)
		})},
		{"revoke an invite", func(t *testing.T) step {
			inv := s.CreateInvite(t, f.adminKey, "member")
			f.values = append(f.values, inv.Token)
			return f.call(http.MethodDelete, "/api/v1/team/invites/"+inv.ID, f.adminKey, nil, http.StatusNoContent,
				f.byAdmin("invite.revoke", "invite", inv.ID, nil))
		}},
		{"accept an invite", func(t *testing.T) step {
			inv := s.CreateInvite(t, f.adminKey, "member")
			f.values = append(f.values, inv.Token)
			login := f.unique("joiner")
			joinerID, joinerKey := s.SignIn(t, login, login+"@example.com")
			return f.call(http.MethodPost, "/api/v1/invites/"+inv.Token+"/accept", joinerKey, nil, http.StatusOK,
				wantEntry{"invite.accept", "invite", inv.ID, "member", joinerID, nil})
		}},
	}
}

func (f *changes) memberChanges() []change {
	s := f.s
	return []change{
		{"make a member an Admin", func(t *testing.T) step {
			id, _ := s.MakeMember(t, f.unique("promoted"))
			return f.call(http.MethodPatch, "/api/v1/team/members/"+id, f.adminKey, map[string]any{"role": "admin"}, http.StatusOK,
				f.byAdmin("member.role", "member", id, map[string]any{"from": "member", "to": "admin"}))
		}},
		{"make an Admin a member", func(t *testing.T) step {
			id, _ := s.MakeAdmin(t, f.unique("demoted"))
			return f.call(http.MethodPatch, "/api/v1/team/members/"+id, f.adminKey, map[string]any{"role": "member"}, http.StatusOK,
				f.byAdmin("member.role", "member", id, map[string]any{"from": "admin", "to": "member"}))
		}},
		{"remove a member", func(t *testing.T) step {
			id, _ := s.MakeMember(t, f.unique("removed"))
			return f.call(http.MethodDelete, "/api/v1/team/members/"+id, f.adminKey, nil, http.StatusNoContent,
				f.byAdmin("member.remove", "member", id, nil))
		}},
	}
}

func (f *changes) teamKeyChanges() []change {
	s := f.s
	return []change{
		{"add a team key", func(t *testing.T) step {
			body := map[string]any{"agent": "codex", "name": "audited", "credential": f.value("sk-team-key")}
			return step{
				perform: func(t *testing.T) *servertest.Response {
					return s.Do(t, http.MethodPost, "/api/v1/team/keys", f.adminKey, body)
				},
				status: http.StatusCreated,
				want: func(t *testing.T, r *servertest.Response) wantEntry {
					return f.byAdmin("team_key.add", "team_key", idOf(t, r), nil)
				},
			}
		}},
		{"remove a team key", func(t *testing.T) step {
			body := map[string]any{"agent": "claude-code", "name": "removed", "credential": f.value("sk-team-key")}
			id := idOf(t, f.mustDo(t, http.MethodPost, "/api/v1/team/keys", f.adminKey, body, http.StatusCreated))
			return f.call(http.MethodDelete, "/api/v1/team/keys/"+id, f.adminKey, nil, http.StatusNoContent,
				f.byAdmin("team_key.remove", "team_key", id, nil))
		}},
	}
}

func (f *changes) secretChanges() []change {
	own, team := "/api/v1/me/secrets/", "/api/v1/team/secrets/"
	byMember := func(action, name string) wantEntry {
		return wantEntry{action, "member_secret", f.memberID + ":" + name, "member", f.memberID, nil}
	}
	return []change{
		{"set a personal secret", func(t *testing.T) step {
			name := f.secretName()
			return f.call(http.MethodPut, own+name, f.memberKey, map[string]any{"value": f.value("personal-value")},
				http.StatusNoContent, byMember("secret.set", name))
		}},
		{"delete a personal secret", func(t *testing.T) step {
			name := f.secretName()
			f.mustDo(t, http.MethodPut, own+name, f.memberKey, map[string]any{"value": f.value("personal-value")}, http.StatusNoContent)
			return f.call(http.MethodDelete, own+name, f.memberKey, nil, http.StatusNoContent, byMember("secret.delete", name))
		}},
		{"set a team secret", func(t *testing.T) step {
			name := f.secretName()
			return f.call(http.MethodPut, team+name, f.adminKey, map[string]any{"value": f.value("team-value")},
				http.StatusNoContent, f.byAdmin("secret.set", "team_secret", name, nil))
		}},
		{"delete a team secret", func(t *testing.T) step {
			name := f.secretName()
			f.mustDo(t, http.MethodPut, team+name, f.adminKey, map[string]any{"value": f.value("team-value")}, http.StatusNoContent)
			return f.call(http.MethodDelete, team+name, f.adminKey, nil, http.StatusNoContent,
				f.byAdmin("secret.delete", "team_secret", name, nil))
		}},
	}
}

// checkNewestEntry fails the test unless the newest entry of the log is
// the one wanted, written at a millisecond time, with details an object and
// none of the values sent.
func checkNewestEntry(t *testing.T, f *changes, want wantEntry) {
	t.Helper()
	p := readAudit(t, f.s, f.adminKey, "")
	if len(p.entries) == 0 {
		t.Fatal("the audit log is empty")
	}
	e := p.entries[0]
	if e.Action != want.action || e.Subject.Kind != want.subjectKind || e.Subject.ID != want.subjectID {
		t.Fatalf("newest entry %s %s/%s, want %s %s/%s",
			e.Action, e.Subject.Kind, e.Subject.ID, want.action, want.subjectKind, want.subjectID)
	}
	if e.Actor.Kind != want.actorKind || e.Actor.ID != want.actorID {
		t.Fatalf("actor {%s, %q}, want {%s, %q}", e.Actor.Kind, e.Actor.ID, want.actorKind, want.actorID)
	}
	if !servertest.MillisUTC.MatchString(e.At) {
		t.Fatalf("at %q, want RFC 3339 UTC with milliseconds", e.At)
	}
	if e.Details == nil {
		t.Fatalf("details is not an object: %s", p.raw[0])
	}
	if want.details != nil {
		got, _ := json.Marshal(e.Details)
		exp, _ := json.Marshal(want.details)
		if string(got) != string(exp) {
			t.Fatalf("details %s, want %s", got, exp)
		}
	}
	for _, v := range f.values {
		if strings.Contains(string(p.raw[0]), v) {
			t.Fatalf("the entry holds the value %q: %s", v, p.raw[0])
		}
	}
}

func TestAuditEntries_PerChange(t *testing.T) {
	s := servertest.New(t)
	db := s.DB().SqlDB
	f := newChanges(t, s)
	all := f.all()

	for _, c := range all {
		t.Run(c.name, func(t *testing.T) {
			st := c.prepare(t)
			before := countEntries(t, db)
			r := st.perform(t)
			if r.Status != st.status {
				t.Fatalf("status %d, want %d: %s", r.Status, st.status, r.Body)
			}
			if after := countEntries(t, db); after != before+1 {
				t.Fatalf("the change left %d audit entries, want exactly 1", after-before)
			}
			checkNewestEntry(t, f, st.want(t, r))
		})
	}

	t.Run("an entry that cannot be written undoes its change", func(t *testing.T) {
		steps := make([]step, len(all))
		for i, c := range all {
			steps[i] = c.prepare(t)
		}
		file := databaseFile(t, s)
		if _, err := file.Exec(`ALTER TABLE outpost_audit RENAME TO outpost_audit_away`); err != nil {
			t.Fatalf("renaming the audit table away: %v", err)
		}
		t.Cleanup(func() {
			if _, err := file.Exec(`ALTER TABLE outpost_audit_away RENAME TO outpost_audit`); err != nil {
				t.Errorf("renaming the audit table back: %v", err)
			}
		})
		for i, c := range all {
			t.Run(c.name, func(t *testing.T) {
				before := s.StoredState(t)
				r := steps[i].perform(t)
				if r.Status != http.StatusInternalServerError {
					t.Fatalf("status %d, want 500: %s", r.Status, r.Body)
				}
				if after := s.StoredState(t); after != before {
					t.Fatalf("the change was made without its entry:\nbefore\n%s\nafter\n%s", before, after)
				}
			})
		}
	})
}

func TestAuditEntries_NoneForRefusedChanges(t *testing.T) {
	s := servertest.New(t)
	db := s.DB().SqlDB
	adminID, adminKey := s.AdminKey(t)
	memberID, memberKey := s.MakeMember(t, "ann")

	type perform func(t *testing.T) *servertest.Response
	now := func(p perform) func(*testing.T) perform { return func(*testing.T) perform { return p } }
	refusals := []struct {
		name    string
		prepare func(t *testing.T) perform
		status  int
		message string
	}{
		{"removing the last Admin", now(func(t *testing.T) *servertest.Response {
			return s.Do(t, http.MethodDelete, "/api/v1/team/members/"+adminID, adminKey, nil)
		}), http.StatusConflict, "cannot remove the last admin"},
		{"accepting a revoked invite", func(t *testing.T) perform {
			inv := s.CreateInvite(t, adminKey, "member")
			if r := s.Do(t, http.MethodDelete, "/api/v1/team/invites/"+inv.ID, adminKey, nil); r.Status != http.StatusNoContent {
				t.Fatalf("revoking the invite: status %d: %s", r.Status, r.Body)
			}
			_, key := s.SignIn(t, "late", "late@example.com")
			return func(t *testing.T) *servertest.Response { return s.Accept(t, key, inv.Token) }
		}, http.StatusGone, "invite revoked"},
		{"a Member adding a team key", now(func(t *testing.T) *servertest.Response {
			return s.Do(t, http.MethodPost, "/api/v1/team/keys", memberKey,
				map[string]any{"agent": "codex", "name": "mine", "credential": "sk-refused"})
		}), http.StatusForbidden, "forbidden"},
		{"a secret with a bad name", now(func(t *testing.T) *servertest.Response {
			return s.Do(t, http.MethodPut, "/api/v1/me/secrets/bad-name", memberKey, map[string]any{"value": "v"})
		}), http.StatusBadRequest, "name must match ^[A-Z_][A-Z0-9_]{0,63}$"},
		{"making an Admin an Admin", now(func(t *testing.T) *servertest.Response {
			return s.Do(t, http.MethodPatch, "/api/v1/team/members/"+adminID, adminKey, map[string]any{"role": "admin"})
		}), http.StatusOK, ""},
		{"making a member a member", now(func(t *testing.T) *servertest.Response {
			return s.Do(t, http.MethodPatch, "/api/v1/team/members/"+memberID, adminKey, map[string]any{"role": "member"})
		}), http.StatusOK, ""},
		{"deleting a personal secret that does not exist", now(func(t *testing.T) *servertest.Response {
			return s.Do(t, http.MethodDelete, "/api/v1/me/secrets/MISSING", memberKey, nil)
		}), http.StatusNotFound, "secret not found"},
		{"removing a team key that does not exist", now(func(t *testing.T) *servertest.Response {
			return s.Do(t, http.MethodDelete, "/api/v1/team/keys/00000000-0000-4000-8000-000000000000", adminKey, nil)
		}), http.StatusNotFound, "team key not found"},
		{"revoking an invite that is no longer pending", func(t *testing.T) perform {
			inv := s.CreateInvite(t, adminKey, "member")
			if r := s.Do(t, http.MethodDelete, "/api/v1/team/invites/"+inv.ID, adminKey, nil); r.Status != http.StatusNoContent {
				t.Fatalf("revoking the invite: status %d: %s", r.Status, r.Body)
			}
			return func(t *testing.T) *servertest.Response {
				return s.Do(t, http.MethodDelete, "/api/v1/team/invites/"+inv.ID, adminKey, nil)
			}
		}, http.StatusConflict, "invite is not pending"},
	}
	for _, rf := range refusals {
		t.Run(rf.name, func(t *testing.T) {
			do := rf.prepare(t)
			before := countEntries(t, db)
			state := s.StoredState(t)
			r := do(t)
			if r.Status != rf.status || r.ErrorMessage() != rf.message {
				t.Fatalf("got %d %q, want %d %q", r.Status, r.ErrorMessage(), rf.status, rf.message)
			}
			if after := s.StoredState(t); after != state {
				t.Fatalf("the refused change changed the team:\nbefore\n%s\nafter\n%s", state, after)
			}
			if after := countEntries(t, db); after != before {
				t.Fatalf("the refused change left %d audit entries", after-before)
			}
		})
	}
}

// record stores entries through the server's database, one transaction
// each.
func record(t *testing.T, db *sql.DB, entries ...audit.Entry) {
	t.Helper()
	ctx := context.Background()
	for _, e := range entries {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := audit.Record(ctx, tx, e); err != nil {
			tx.Rollback()
			t.Fatalf("Record(%s): %v", e.Action, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}

// storedIDs are the ids of the stored entries, oldest first.
func storedIDs(t *testing.T, db *sql.DB) []int64 {
	t.Helper()
	rows, err := db.Query(`SELECT id FROM outpost_audit ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func clearLog(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`DELETE FROM outpost_audit`); err != nil {
		t.Fatal(err)
	}
}

func newest(ids []int64, from, to int) []int64 {
	out := []int64{}
	for i := to; i >= from; i-- {
		out = append(out, ids[i])
	}
	return out
}

// sevenEntries are seven entries an hour apart from base plus an hour, of
// two actors and two actions, each with its number in its details.
func sevenEntries(base time.Time) []audit.Entry {
	actors := []audit.Actor{{Kind: "member", ID: "user-a"}, {Kind: "member", ID: "user-b"}}
	actions := []string{"secret.set", "team_key.add"}
	var seven []audit.Entry
	for i := 1; i <= 7; i++ {
		seven = append(seven, audit.Entry{
			At:          base.Add(time.Duration(i) * time.Hour),
			Actor:       actors[i%2],
			Action:      actions[(i/2)%2],
			SubjectKind: "team_secret",
			SubjectID:   fmt.Sprintf("NAME_%d", i),
			Details:     map[string]any{"n": i},
		})
	}
	return seven
}

// checkPage fails the test unless the page holds the ids, newest first, and
// next_before is next (nil for null).
func checkPage(t *testing.T, p page, ids []int64, next *int64) {
	t.Helper()
	if got := p.ids(); !slices.Equal(got, ids) {
		t.Fatalf("ids %v, want %v", got, ids)
	}
	switch {
	case next == nil && p.nextBefore != nil:
		t.Fatalf("next_before %d, want null", *p.nextBefore)
	case next != nil && (p.nextBefore == nil || *p.nextBefore != *next):
		t.Fatalf("next_before %v, want %d", p.nextBefore, *next)
	}
}

// checkDefaultLimit fails the test unless a read without a limit of a log
// of 150 entries answers the newest 100 and the id after which to go on.
func checkDefaultLimit(t *testing.T, s *servertest.Server, credential string) {
	t.Helper()
	db := s.DB().SqlDB
	clearLog(t, db)
	var many []audit.Entry
	for i := 0; i < 150; i++ {
		many = append(many, audit.Entry{Actor: audit.Actor{Kind: "member", ID: "user-a"}, Action: "secret.set", SubjectKind: "team_secret", SubjectID: "X"})
	}
	record(t, db, many...)
	p := readAudit(t, s, credential, "")
	if len(p.entries) != 100 {
		t.Fatalf("%d entries, want 100", len(p.entries))
	}
	if p.nextBefore == nil || *p.nextBefore != p.entries[99].ID {
		t.Fatalf("next_before %v, want %d", p.nextBefore, p.entries[99].ID)
	}
}

func TestReadAudit_FiltersAndPages(t *testing.T) {
	s := servertest.New(t)
	db := s.DB().SqlDB
	_, adminKey := s.AdminKey(t)
	clearLog(t, db)

	base := time.Now().UTC().Truncate(time.Hour).Add(-48 * time.Hour)
	at := func(i int) time.Time { return base.Add(time.Duration(i) * time.Hour) }
	seven := sevenEntries(base)
	record(t, db, seven...)
	ids := storedIDs(t, db)
	if len(ids) != 7 {
		t.Fatalf("%d stored entries, want 7", len(ids))
	}
	matching := func(keep func(audit.Entry) bool) []int64 {
		out := []int64{}
		for i := 6; i >= 0; i-- {
			if keep(seven[i]) {
				out = append(out, ids[i])
			}
		}
		return out
	}
	ptr := func(id int64) *int64 { return &id }

	cases := []struct {
		name  string
		query string
		ids   []int64
		next  *int64
	}{
		{"the first page", "limit=3", newest(ids, 4, 6), ptr(ids[4])},
		{"the second page", fmt.Sprintf("before=%d&limit=3", ids[4]), newest(ids, 1, 3), ptr(ids[1])},
		{"the last page", fmt.Sprintf("before=%d&limit=3", ids[1]), newest(ids, 0, 0), nil},
		{"every entry", "", newest(ids, 0, 6), nil},
		{"one action", "action=secret.set", matching(func(e audit.Entry) bool { return e.Action == "secret.set" }), nil},
		{"one actor", "actor=user-a", matching(func(e audit.Entry) bool { return e.Actor.ID == "user-a" }), nil},
		{"a time range", url.Values{"since": {at(3).Format(time.RFC3339)}, "until": {at(5).Format(time.RFC3339)}}.Encode(), newest(ids, 2, 4), nil},
		{"one entry", "limit=1", newest(ids, 6, 6), ptr(ids[6])},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checkPage(t, readAudit(t, s, adminKey, tc.query), tc.ids, tc.next)
		})
	}

	t.Run("an entry as it was recorded", func(t *testing.T) {
		p := readAudit(t, s, adminKey, "limit=1")
		e := p.entries[0]
		want := seven[6]
		if e.At != want.At.Format(audit.TimeLayout) || e.Actor.Kind != want.Actor.Kind ||
			e.Actor.ID != want.Actor.ID || e.Action != want.Action ||
			e.Subject.Kind != want.SubjectKind || e.Subject.ID != want.SubjectID || e.Details["n"] != float64(7) {
			t.Fatalf("entry %s, want %+v", p.raw[0], want)
		}
	})

	t.Run("the default limit is 100", func(t *testing.T) { checkDefaultLimit(t, s, adminKey) })

	t.Run("a page that ends the log", func(t *testing.T) {
		clearLog(t, db)
		record(t, db, seven[:6]...)
		six := storedIDs(t, db)
		checkPage(t, readAudit(t, s, adminKey, fmt.Sprintf("before=%d&limit=3", six[3])), newest(six, 0, 2), nil)
	})
}

func TestReadAudit_RejectsBadRequests(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	_, memberKey := s.MakeMember(t, "ann")
	withoutAdmin := s.CreatePAT(t, adminKey, servertest.ScopesBut("team:admin")...)
	withAdmin := s.CreatePAT(t, adminKey, "team:admin")

	cases := []struct {
		name       string
		credential string
		query      string
		status     int
		message    string
	}{
		{"a Member's key", memberKey, "", http.StatusForbidden, "forbidden"},
		{"an Admin's PAT without team:admin", withoutAdmin, "", http.StatusForbidden, "insufficient permissions"},
		{"limit 0", adminKey, "limit=0", http.StatusBadRequest, "limit must be 1 to 500"},
		{"limit 501", adminKey, "limit=501", http.StatusBadRequest, "limit must be 1 to 500"},
		{"a limit that is not a number", adminKey, "limit=ten", http.StatusBadRequest, "limit must be 1 to 500"},
		{"since that is not a time", adminKey, "since=yesterday", http.StatusBadRequest, "since must be an RFC 3339 time"},
		{"until that is not a time", adminKey, "until=tomorrow", http.StatusBadRequest, "until must be an RFC 3339 time"},
		{"before that is not an id", adminKey, "before=x", http.StatusBadRequest, "before must be an entry id"},
		{"limit 500", adminKey, "limit=500", http.StatusOK, ""},
		{"an Admin's PAT with team:admin", withAdmin, "", http.StatusOK, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := "/api/v1/team/audit"
			if tc.query != "" {
				path += "?" + tc.query
			}
			before, entries := s.StoredState(t), countEntries(t, s.DB().SqlDB)
			r := s.Do(t, http.MethodGet, path, tc.credential, nil)
			if r.Status != tc.status || r.ErrorMessage() != tc.message {
				t.Fatalf("got %d %q, want %d %q: %s", r.Status, r.ErrorMessage(), tc.status, tc.message, r.Body)
			}
			if after := s.StoredState(t); after != before {
				t.Fatalf("reading the audit log changed the stored state:\nbefore %s\nafter %s", before, after)
			}
			if after := countEntries(t, s.DB().SqlDB); after != entries {
				t.Fatalf("reading the audit log left %d audit entries", after-entries)
			}
		})
	}
}

// subjectsOf are the subject ids of the stored entries, oldest first.
func subjectsOf(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT subject_id FROM outpost_audit ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func hasSubject(t *testing.T, db *sql.DB, subject string) bool {
	t.Helper()
	return slices.Contains(subjectsOf(t, db), subject)
}

// goneWithin waits up to a second for the entry of the subject to be
// removed.
func goneWithin(t *testing.T, db *sql.DB, subject string) bool {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if !hasSubject(t, db, subject) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func aged(at time.Time, subject string) audit.Entry {
	return audit.Entry{
		At:          at,
		Actor:       audit.Actor{Kind: "member", ID: "user-a"},
		Action:      "secret.set",
		SubjectKind: "team_secret",
		SubjectID:   subject,
	}
}

func TestPrune_KeepsOneYear(t *testing.T) {
	const day = 24 * time.Hour
	ctx := context.Background()

	t.Run("Prune and the pruner", func(t *testing.T) {
		s := servertest.New(t)
		db := s.DB().SqlDB
		clearLog(t, db)
		now := time.Now().UTC()
		record(t, db,
			aged(now.Add(-366*day), "366 days"),
			aged(now.Add(-365*day-time.Minute), "a minute over 365 days"),
			aged(now.Add(-365*day+time.Minute), "a minute under 365 days"),
			aged(now.Add(-day), "a day"),
		)
		if err := audit.Prune(ctx, db, now); err != nil {
			t.Fatalf("Prune: %v", err)
		}
		if got, want := subjectsOf(t, db), []string{"a minute under 365 days", "a day"}; !slices.Equal(got, want) {
			t.Fatalf("kept %v, want %v", got, want)
		}

		stop := audit.StartPruner(ctx, db, 20*time.Millisecond, func() time.Time { return now })
		record(t, db, aged(now.Add(-400*day), "400 days"))
		gone := goneWithin(t, db, "400 days")
		stop()
		if !gone {
			t.Fatal("the pruner left an entry 400 days old for a second")
		}
		if got, want := subjectsOf(t, db), []string{"a minute under 365 days", "a day"}; !slices.Equal(got, want) {
			t.Fatalf("the pruner kept %v, want %v", got, want)
		}
		if audit.PruneEvery != 24*time.Hour {
			t.Fatalf("PruneEvery %v, want 24h", audit.PruneEvery)
		}
	})

	t.Run("at start", func(t *testing.T) {
		configDir, dataDir := t.TempDir(), t.TempDir()
		t.Run("an earlier start", func(t *testing.T) {
			first := servertest.New(t, servertest.WithDirs(configDir, dataDir))
			now := time.Now().UTC()
			record(t, first.DB().SqlDB, aged(now.Add(-400*day), "400 days"), aged(now.Add(-day), "a day"))
		})
		s := servertest.New(t, servertest.WithDirs(configDir, dataDir))
		db := s.DB().SqlDB
		if hasSubject(t, db, "400 days") {
			t.Fatal("the start kept an entry 400 days old")
		}
		if !hasSubject(t, db, "a day") {
			t.Fatal("the start removed an entry a day old")
		}
		if s.AuditPruneEvery() != audit.PruneEvery {
			t.Fatalf("AuditPruneEvery %v, want %v", s.AuditPruneEvery(), audit.PruneEvery)
		}
	})

	t.Run("while the server runs", func(t *testing.T) {
		s := servertest.New(t, servertest.WithAuditPruneEvery(50*time.Millisecond))
		db := s.DB().SqlDB
		record(t, db, aged(time.Now().UTC().Add(-400*day), "400 days"))
		if !goneWithin(t, db, "400 days") {
			t.Fatal("the running server left an entry 400 days old for a second")
		}
	})
}

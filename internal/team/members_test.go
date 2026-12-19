package team_test

import (
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// outpostScopesBut returns every scope Outpost registers except the one named.
func outpostScopesBut(except string) []string {
	var scopes []string
	for _, s := range []string{"tasks:read", "tasks:drive", "items:read", "items:write", "decisions:answer", "workspaces:admin", "team:admin", "team:read"} {
		if s != except {
			scopes = append(scopes, s)
		}
	}
	return scopes
}

func usernames(ms []member) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.Username)
	}
	return out
}

func roles(ms []member) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.Role)
	}
	return out
}

func userStatus(t *testing.T, s *servertest.Server, credential string) int {
	t.Helper()
	return s.Do(t, http.MethodGet, "/api/v1/user", credential, nil).Status
}

func apikitRole(t *testing.T, s *servertest.Server, userID string) string {
	t.Helper()
	r := s.Do(t, http.MethodGet, "/api/v1/users/"+userID, s.AdminToken, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET /api/v1/users/%s: status %d: %s", userID, r.Status, r.Body)
	}
	var u struct {
		Role string `json:"role"`
	}
	r.JSON(t, &u)
	return u.Role
}

func promoteNonMember(t *testing.T, s *servertest.Server, login string) string {
	t.Helper()
	id, _ := s.SignIn(t, login, login+"@example.com")
	if r := s.Do(t, http.MethodPost, "/api/v1/users/"+id+"/promote", s.AdminToken, nil); r.Status >= 300 {
		t.Fatalf("promoting %s: status %d: %s", login, r.Status, r.Body)
	}
	return id
}

func TestGetTeam_ListsMembersInJoinOrder(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	_, amyKey := s.SignIn(t, "amy", "amy@example.com")
	zedID, zedKey := s.SignIn(t, "zed", "zed@example.com")
	forAmy := s.CreateInvite(t, adminKey, "member")
	forZed := s.CreateInvite(t, adminKey, "member")
	if r := s.Accept(t, zedKey, forZed.Token); r.Status != http.StatusOK {
		t.Fatalf("zed accepting: status %d: %s", r.Status, r.Body)
	}
	if r := s.Accept(t, amyKey, forAmy.Token); r.Status != http.StatusOK {
		t.Fatalf("amy accepting: status %d: %s", r.Status, r.Body)
	}

	r := s.Do(t, http.MethodGet, "/api/v1/team", amyKey, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET /api/v1/team as a member: status %d: %s", r.Status, r.Body)
	}
	var team struct {
		Name    string   `json:"name"`
		Members []member `json:"members"`
	}
	r.JSON(t, &team)
	if team.Name != servertest.TeamName {
		t.Fatalf("name %q, want %q", team.Name, servertest.TeamName)
	}
	if got := usernames(team.Members); !reflect.DeepEqual(got, []string{"admin", "zed", "amy"}) {
		t.Fatalf("members %v, want [admin zed amy]", got)
	}
	if got := roles(team.Members); !reflect.DeepEqual(got, []string{"admin", "member", "member"}) {
		t.Fatalf("roles %v, want [admin member member]", got)
	}
	for _, m := range team.Members {
		if m.ID == "" || m.Email == "" {
			t.Fatalf("a member lacks id or email: %+v", m)
		}
	}

	if r := s.Do(t, http.MethodDelete, "/api/v1/team/members/"+zedID, adminKey, nil); r.Status != http.StatusNoContent {
		t.Fatalf("removing zed: status %d: %s", r.Status, r.Body)
	}
	_, zedKey = s.SignIn(t, "zed", "zed@example.com")
	again := s.CreateInvite(t, adminKey, "member")
	if r := s.Accept(t, zedKey, again.Token); r.Status != http.StatusOK {
		t.Fatalf("zed accepting again: status %d: %s", r.Status, r.Body)
	}
	if got := usernames(teamMembers(t, s)); !reflect.DeepEqual(got, []string{"admin", "amy", "zed"}) {
		t.Fatalf("members after zed rejoined %v, want [admin amy zed]", got)
	}
}

func TestSetRole(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	id, key := s.MakeMember(t, "pat")

	setRole := func(role string) {
		t.Helper()
		r := s.Do(t, http.MethodPatch, "/api/v1/team/members/"+id, adminKey, map[string]any{"role": role})
		if r.Status != http.StatusOK {
			t.Fatalf("setting role %s: status %d: %s", role, r.Status, r.Body)
		}
		var m member
		r.JSON(t, &m)
		if m.Role != role || m.ID != id || m.Username == "" || m.Email == "" {
			t.Fatalf("answer %s, want the member with role %s", r.Body, role)
		}
		if got := roleOf(t, s, id); got != role {
			t.Fatalf("the team lists role %q, want %q", got, role)
		}
	}

	setRole("admin")
	if r := s.Do(t, http.MethodPost, "/api/v1/team/invites", key, map[string]any{}); r.Status != http.StatusCreated {
		t.Fatalf("the promoted member creating an invite: status %d: %s", r.Status, r.Body)
	}
	setRole("member")
	if r := s.Do(t, http.MethodPost, "/api/v1/team/invites", key, map[string]any{}); r.Status != http.StatusForbidden {
		t.Fatalf("the demoted member creating an invite: status %d, want 403", r.Status)
	}
}

func TestRemoveMember_RevokesCredentials(t *testing.T) {
	for _, role := range []string{"member", "admin"} {
		t.Run(role, func(t *testing.T) {
			s := servertest.New(t)
			_, adminKey := s.AdminKey(t)
			id, key := s.MakeMember(t, "leaver")
			if role == "admin" {
				id, key = s.MakeAdmin(t, "leaver-admin")
			}
			pat1 := s.CreatePAT(t, key, "team:read")
			pat2 := s.CreatePAT(t, key, "users:read")
			if r := s.Do(t, http.MethodDelete, "/api/v1/team/members/"+id, adminKey, nil); r.Status != http.StatusNoContent {
				t.Fatalf("removing: status %d: %s", r.Status, r.Body)
			}
			if got := roleOf(t, s, id); got != "" {
				t.Fatalf("the removed member is still listed with role %q", got)
			}
			for name, cred := range map[string]string{"API key": key, "first PAT": pat1, "second PAT": pat2} {
				if got := userStatus(t, s, cred); got != http.StatusUnauthorized {
					t.Fatalf("the %s answers %d on GET /api/v1/user, want 401", name, got)
				}
			}
			if got := apikitRole(t, s, id); got != "user" {
				t.Fatalf("apikit role %q, want user", got)
			}
		})
	}
}

func TestLastAdminIsKept(t *testing.T) {
	cases := []struct {
		name   string
		method string
		body   any
	}{
		{"remove", http.MethodDelete, nil},
		{"demote", http.MethodPatch, map[string]any{"role": "member"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := servertest.New(t)
			adminID, adminKey := s.AdminKey(t)
			adminPAT := s.CreatePAT(t, adminKey, "team:admin", "team:read", "users:read")
			promoteNonMember(t, s, "outside-admin")

			r := s.Do(t, tc.method, "/api/v1/team/members/"+adminID, adminKey, tc.body)
			if r.Status != http.StatusConflict || r.ErrorMessage() != "cannot remove the last admin" {
				t.Fatalf("got %d %q, want 409 cannot remove the last admin", r.Status, r.ErrorMessage())
			}
			if got := userStatus(t, s, adminKey); got != http.StatusOK {
				t.Fatalf("the Admin's API key answers %d, want 200", got)
			}
			if got := userStatus(t, s, adminPAT); got != http.StatusOK {
				t.Fatalf("the Admin's PAT answers %d, want 200", got)
			}
			if got := roleOf(t, s, adminID); got != "admin" {
				t.Fatalf("the Admin is listed with role %q, want admin", got)
			}
		})
	}
}

func TestAdminEndpoints_RefuseNonAdmins(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	_, memberKey := s.MakeMember(t, "mo")
	targetID, _ := s.MakeMember(t, "target")
	pending := s.CreateInvite(t, adminKey, "member")

	type endpoint struct {
		method, path string
		body         any
	}
	endpoints := []endpoint{
		{http.MethodPost, "/api/v1/team/invites", map[string]any{}},
		{http.MethodGet, "/api/v1/team/invites", nil},
		{http.MethodDelete, "/api/v1/team/invites/" + pending.ID, nil},
		{http.MethodPatch, "/api/v1/team/members/" + targetID, map[string]any{"role": "admin"}},
		{http.MethodDelete, "/api/v1/team/members/" + targetID, nil},
	}
	callers := []struct {
		name       string
		credential string
		want       string
	}{
		{"a Member's API key", memberKey, "forbidden"},
		{"an Admin's PAT without team:admin", s.CreatePAT(t, adminKey, outpostScopesBut("team:admin")...), "insufficient permissions"},
		{"a Member's PAT without team:admin", s.CreatePAT(t, memberKey, outpostScopesBut("team:admin")...), "insufficient permissions"},
		{"a Member's PAT with team:admin", s.CreatePAT(t, memberKey, "team:admin"), "forbidden"},
	}
	for _, c := range callers {
		for _, e := range endpoints {
			t.Run(c.name+" "+e.method+" "+e.path, func(t *testing.T) {
				invites, members := listedInvites(t, s), teamMembers(t, s)
				r := s.Do(t, e.method, e.path, c.credential, e.body)
				if r.Status != http.StatusForbidden || r.ErrorMessage() != c.want {
					t.Fatalf("got %d %q, want 403 %q", r.Status, r.ErrorMessage(), c.want)
				}
				if after := listedInvites(t, s); !reflect.DeepEqual(after, invites) {
					t.Fatalf("the invites changed")
				}
				if after := teamMembers(t, s); !reflect.DeepEqual(after, members) {
					t.Fatalf("the members changed from %v to %v", members, after)
				}
			})
		}
	}

	t.Run("an Admin's PAT with team:admin", func(t *testing.T) {
		adminPAT := s.CreatePAT(t, adminKey, "team:admin")
		for _, e := range endpoints {
			if r := s.Do(t, e.method, e.path, adminPAT, e.body); r.Status < 200 || r.Status >= 300 {
				t.Fatalf("%s %s: status %d: %s", e.method, e.path, r.Status, r.Body)
			}
		}
	})
}

func TestMemberEndpoints_RejectBadInput(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	memberID, _ := s.MakeMember(t, "mel")
	outsiderID, _ := s.SignIn(t, "outsider", "outsider@example.com")
	cases := []struct {
		name   string
		method string
		id     string
		body   any
		status int
		field  string
	}{
		{"role owner", http.MethodPatch, memberID, map[string]any{"role": "owner"}, http.StatusBadRequest, "role"},
		{"empty role", http.MethodPatch, memberID, map[string]any{"role": ""}, http.StatusBadRequest, "role"},
		{"unknown id", http.MethodPatch, "no-such-user", map[string]any{"role": "admin"}, http.StatusNotFound, ""},
		{"role change of a non-member", http.MethodPatch, outsiderID, map[string]any{"role": "admin"}, http.StatusNotFound, ""},
		{"removal of a non-member", http.MethodDelete, outsiderID, nil, http.StatusNotFound, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := teamMembers(t, s)
			r := s.Do(t, tc.method, "/api/v1/team/members/"+tc.id, adminKey, tc.body)
			if r.Status != tc.status {
				t.Fatalf("status %d, want %d: %s", r.Status, tc.status, r.Body)
			}
			if tc.field != "" && !strings.Contains(r.ErrorMessage(), tc.field) {
				t.Fatalf("message %q does not name %s", r.ErrorMessage(), tc.field)
			}
			if after := teamMembers(t, s); !reflect.DeepEqual(after, before) {
				t.Fatalf("the members changed from %v to %v", before, after)
			}
			if got := apikitRole(t, s, outsiderID); got != "user" {
				t.Fatalf("the non-member's apikit role is %q, want user", got)
			}
		})
	}
}

// teamModel is the team as the member endpoints should leave it: each
// member's id and role.
type teamModel map[string]string

type memberOp struct {
	kind string // promote, demote or remove
	id   string
}

type opAnswer struct {
	status  int
	message string
}

const lastAdminMessage = "cannot remove the last admin"

func (m teamModel) admins() int {
	n := 0
	for _, r := range m {
		if r == "admin" {
			n++
		}
	}
	return n
}

// apply runs one operation on the model and returns the answer it should get.
func (m teamModel) apply(op memberOp) opAnswer {
	role, member := m[op.id]
	if !member {
		return opAnswer{status: http.StatusNotFound}
	}
	switch op.kind {
	case "promote":
		m[op.id] = "admin"
		return opAnswer{status: http.StatusOK}
	case "demote":
		if role == "admin" && m.admins() == 1 {
			return opAnswer{http.StatusConflict, lastAdminMessage}
		}
		m[op.id] = "member"
		return opAnswer{status: http.StatusOK}
	default:
		if role == "admin" && m.admins() == 1 {
			return opAnswer{http.StatusConflict, lastAdminMessage}
		}
		delete(m, op.id)
		return opAnswer{status: http.StatusNoContent}
	}
}

// permutations returns every order of the indexes 0..n-1.
func permutations(n int) [][]int {
	if n == 0 {
		return [][]int{{}}
	}
	var out [][]int
	for _, p := range permutations(n - 1) {
		for i := 0; i <= len(p); i++ {
			q := append(append(append([]int{}, p[:i]...), n-1), p[i:]...)
			out = append(out, q)
		}
	}
	return out
}

func TestAdminCount_NeverReachesZero(t *testing.T) {
	s := servertest.New(t)
	var people atomic.Int64
	newLogin := func() string { return fmt.Sprintf("person-%d", people.Add(1)) }

	rapid.Check(t, func(rt *rapid.T) {
		// Start every run from an empty team.
		if _, err := s.DB().SqlDB.Exec(`DELETE FROM org_members WHERE org_id = ?`, s.TeamID()); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB().SqlDB.Exec(`UPDATE users SET role = 'user'`); err != nil {
			t.Fatal(err)
		}

		size := rapid.IntRange(2, 6).Draw(rt, "members")
		admins := rapid.IntRange(1, min(3, size)).Draw(rt, "admins")
		model := teamModel{}
		for i := range size {
			if i < admins {
				id, _ := s.MakeAdmin(t, newLogin())
				model[id] = "admin"
			} else {
				id, _ := s.MakeMember(t, newLogin())
				model[id] = "member"
			}
		}
		for range rapid.IntRange(0, 2).Draw(rt, "outside admins") {
			promoteNonMember(t, s, newLogin())
		}

		batches := rapid.IntRange(1, 20).Draw(rt, "batches")
		for b := range batches {
			ids := make([]string, 0, len(model))
			for id := range model {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			n := rapid.IntRange(1, 4).Draw(rt, fmt.Sprintf("batch %d size", b))
			ops := make([]memberOp, n)
			for i := range ops {
				ops[i] = memberOp{
					kind: rapid.SampledFrom([]string{"promote", "demote", "remove"}).Draw(rt, fmt.Sprintf("batch %d op %d", b, i)),
					id:   rapid.SampledFrom(ids).Draw(rt, fmt.Sprintf("batch %d target %d", b, i)),
				}
			}

			answers := make([]opAnswer, n)
			var wg sync.WaitGroup
			for i, op := range ops {
				wg.Add(1)
				go func() {
					defer wg.Done()
					var r *servertest.Response
					switch op.kind {
					case "promote":
						r = s.Do(t, http.MethodPatch, "/api/v1/team/members/"+op.id, s.AdminToken, map[string]any{"role": "admin"})
					case "demote":
						r = s.Do(t, http.MethodPatch, "/api/v1/team/members/"+op.id, s.AdminToken, map[string]any{"role": "member"})
					default:
						r = s.Do(t, http.MethodDelete, "/api/v1/team/members/"+op.id, s.AdminToken, nil)
					}
					a := opAnswer{status: r.Status}
					if r.Status == http.StatusConflict {
						a.message = r.ErrorMessage()
					}
					answers[i] = a
				}()
			}
			wg.Wait()

			observed := teamModel{}
			for _, m := range teamMembers(t, s) {
				observed[m.ID] = m.Role
			}
			if observed.admins() < 1 {
				rt.Fatalf("the team has no Admin after batch %d", b)
			}

			var matched teamModel
			for _, order := range permutations(n) {
				trial := maps.Clone(model)
				want := make([]opAnswer, n)
				for _, i := range order {
					want[i] = trial.apply(ops[i])
				}
				if reflect.DeepEqual(want, answers) && maps.Equal(trial, observed) {
					matched = trial
					break
				}
			}
			if matched == nil {
				rt.Fatalf("batch %d %v answered %v leaving %v, which no serial order of the batch gives from %v", b, ops, answers, observed, model)
			}
			model = matched
		}
	})
}

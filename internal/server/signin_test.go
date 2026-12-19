package server_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// teamAnswer is the body of GET /api/v1/team.
type teamAnswer struct {
	Name    string       `json:"name"`
	Members []teamMember `json:"members"`
}

type teamMember struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Email    string `json:"email"`
	Role     string `json:"role"`
}

func getTeam(t *testing.T, s *servertest.Server, credential string) teamAnswer {
	t.Helper()
	r := s.Do(t, http.MethodGet, "/api/v1/team", credential, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET /api/v1/team: status %d: %s", r.Status, r.Body)
	}
	var team teamAnswer
	r.JSON(t, &team)
	return team
}

func countUsers(t *testing.T, s *servertest.Server) int {
	t.Helper()
	var n int
	if err := s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSignIn_ConfiguredProviderReturnsKey(t *testing.T) {
	s := servertest.New(t)
	r := s.SignInRequest(t, "ada", "ada@example.com")
	if r.Status != http.StatusOK {
		t.Fatalf("sign-in: status %d: %s", r.Status, r.Body)
	}
	var a servertest.SignInAnswer
	r.JSON(t, &a)
	if a.APIKey.Key == "" || a.APIKey.KeyID == "" || a.User.ID == "" || a.User.Email != "ada@example.com" {
		t.Fatalf("sign-in answer lacks the user or the key: %s", r.Body)
	}
	if got := s.Do(t, http.MethodGet, "/api/v1/user", a.APIKey.Key, nil); got.Status != http.StatusOK {
		t.Fatalf("GET /api/v1/user with the new key: status %d: %s", got.Status, got.Body)
	}
}

func TestSignIn_UnknownProviderIs404(t *testing.T) {
	s := servertest.New(t, servertest.WithOIDCProvider("corp", servertest.ClosedPortURL(t)))
	for _, name := range []string{"google", "gitlab", "keycloak"} {
		t.Run(name, func(t *testing.T) {
			before := countUsers(t, s)
			r := s.Do(t, http.MethodPost, "/api/v1/auth/callback", "", map[string]any{
				"provider": name, "code": "x", "redirect_uri": servertest.RedirectURI,
			})
			if r.Status != http.StatusNotFound {
				t.Fatalf("status %d, want 404: %s", r.Status, r.Body)
			}
			if got, want := r.ErrorMessage(), "unknown provider: "+name; got != want {
				t.Fatalf("message %q, want %q", got, want)
			}
			if after := countUsers(t, s); after != before {
				t.Fatalf("users went from %d to %d", before, after)
			}
			if r.Header.Get("X-Request-ID") == "" {
				t.Fatal("the 404 carries no X-Request-ID: apikit's middleware did not run")
			}
		})
	}
	t.Run("a body with data after the JSON value", func(t *testing.T) {
		body := `{"provider":"gitlab","code":"x","redirect_uri":"` + servertest.RedirectURI + `"} x`
		resp, err := http.Post(s.URL+"/api/v1/auth/callback", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status %d, want 404", resp.StatusCode)
		}
	})
	t.Run("configured but unreachable", func(t *testing.T) {
		r := s.Do(t, http.MethodPost, "/api/v1/auth/callback", "", map[string]any{
			"provider": "corp", "code": "x", "redirect_uri": servertest.RedirectURI,
		})
		if r.Status == http.StatusNotFound {
			t.Fatalf("a configured provider was answered 404: %s", r.Body)
		}
	})
}

func TestSignIn_BootstrapAdminEmailJoinsAsAdmin(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, s *servertest.Server) (outsider string)
	}{
		{"fresh server with no apikit admin yet", func(*testing.T, *servertest.Server) string { return "" }},
		{"a user the admin token created with the bootstrap email first", func(t *testing.T, s *servertest.Server) string {
			r := s.Do(t, http.MethodPost, "/api/v1/users", s.AdminToken, map[string]any{
				"username": "preset", "email": servertest.AdminEmail, "provider": "github", "provider_id": "424242",
			})
			if r.Status != http.StatusCreated {
				t.Fatalf("creating a user with the admin token: status %d: %s", r.Status, r.Body)
			}
			var u struct {
				ID string `json:"id"`
			}
			r.JSON(t, &u)
			return u.ID
		}},
		{"apikit admins and a team Admin exist already", func(t *testing.T, s *servertest.Server) string {
			// A team Admin added by the admin token through apikit's org routes.
			leadID, _ := s.SignIn(t, "lead", "lead@example.com")
			if r := s.Do(t, http.MethodPut, "/api/v1/orgs/"+s.TeamID()+"/members/"+leadID, s.AdminToken, nil); r.Status >= 300 {
				t.Fatalf("adding lead to the team: status %d: %s", r.Status, r.Body)
			}
			if r := s.Do(t, http.MethodPost, "/api/v1/users/"+leadID+"/promote", s.AdminToken, nil); r.Status >= 300 {
				t.Fatalf("promoting lead: status %d: %s", r.Status, r.Body)
			}
			// Another signed-in user the admin token promoted.
			opsID, _ := s.SignIn(t, "ops", "ops@example.com")
			if r := s.Do(t, http.MethodPost, "/api/v1/users/"+opsID+"/promote", s.AdminToken, nil); r.Status >= 300 {
				t.Fatalf("promoting ops: status %d: %s", r.Status, r.Body)
			}
			return ""
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := servertest.New(t)
			outsider := tc.setup(t, s)
			email := strings.ToUpper(servertest.AdminEmail[:1]) + servertest.AdminEmail[1:5] + "@EXAMPLE.com"
			_, key := s.SignIn(t, "boot", email)
			team := getTeam(t, s, key)
			var found []teamMember
			for _, m := range team.Members {
				if m.Email == email {
					found = append(found, m)
				}
			}
			if len(found) != 1 || found[0].Role != "admin" {
				t.Fatalf("the team lists %v for %s, want one member with role admin; team: %+v", found, email, team)
			}
			for _, m := range team.Members {
				if m.ID == outsider {
					t.Fatalf("a user who never signed in joined the team: %+v", m)
				}
			}
		})
	}
}

// snapshot is the team's invites and members as the admin token sees them.
func snapshot(t *testing.T, s *servertest.Server) (string, string) {
	t.Helper()
	invites := s.Do(t, http.MethodGet, "/api/v1/team/invites", s.AdminToken, nil)
	team := s.Do(t, http.MethodGet, "/api/v1/team", s.AdminToken, nil)
	if invites.Status != http.StatusOK || team.Status != http.StatusOK {
		t.Fatalf("reading the team as the admin token: %d %d", invites.Status, team.Status)
	}
	return string(invites.Body), string(team.Body)
}

func TestSignIn_NonMemberIsRefusedTeamEndpoints(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	pending := s.CreateInvite(t, adminKey, "member")
	targetID, _ := s.MakeMember(t, "target")

	nonMembers := []struct {
		name string
		key  func(t *testing.T) string
	}{
		{"first sign-in with another email", func(t *testing.T) string {
			_, key := s.SignIn(t, "newcomer", "newcomer@example.com")
			return key
		}},
		{"a removed former Admin who signed in again", func(t *testing.T) string {
			id, _ := s.MakeAdmin(t, "former")
			if r := s.Do(t, http.MethodDelete, "/api/v1/team/members/"+id, adminKey, nil); r.Status != http.StatusNoContent {
				t.Fatalf("removing the former Admin: status %d: %s", r.Status, r.Body)
			}
			_, key := s.SignIn(t, "former", "former@example.com")
			return key
		}},
		{"a non-member the admin token promoted to apikit admin", func(t *testing.T) string {
			id, key := s.SignIn(t, "outsider", "outsider@example.com")
			if r := s.Do(t, http.MethodPost, "/api/v1/users/"+id+"/promote", s.AdminToken, nil); r.Status >= 300 {
				t.Fatalf("promoting: status %d: %s", r.Status, r.Body)
			}
			return key
		}},
	}
	endpoints := []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/v1/team", nil},
		{http.MethodPost, "/api/v1/team/invites", map[string]any{}},
		{http.MethodGet, "/api/v1/team/invites", nil},
		{http.MethodDelete, "/api/v1/team/invites/" + pending.ID, nil},
		{http.MethodPatch, "/api/v1/team/members/" + targetID, map[string]any{"role": "admin"}},
		{http.MethodDelete, "/api/v1/team/members/" + targetID, nil},
	}
	for _, nm := range nonMembers {
		t.Run(nm.name, func(t *testing.T) {
			key := nm.key(t)
			for _, e := range endpoints {
				invites, members := snapshot(t, s)
				r := s.Do(t, e.method, e.path, key, e.body)
				if r.Status != http.StatusForbidden || r.ErrorMessage() != "not a member of the team" {
					t.Fatalf("%s %s: got %d %q, want 403 not a member of the team", e.method, e.path, r.Status, r.ErrorMessage())
				}
				if i, m := snapshot(t, s); i != invites || m != members {
					t.Fatalf("%s %s changed the invites or the members", e.method, e.path)
				}
			}
			for _, path := range []string{"/api/v1/user", "/api/v1/user/keys", "/api/v1/user/tokens"} {
				if r := s.Do(t, http.MethodGet, path, key, nil); r.Status != http.StatusOK {
					t.Fatalf("GET %s: status %d: %s", path, r.Status, r.Body)
				}
			}
			r := s.Do(t, http.MethodPost, "/api/v1/user/tokens", key, map[string]any{"name": "t", "permissions": []string{"users:read"}})
			if r.Status != http.StatusCreated {
				t.Fatalf("POST /api/v1/user/tokens: status %d: %s", r.Status, r.Body)
			}
		})
	}
}

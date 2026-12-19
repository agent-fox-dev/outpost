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
		})
	}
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
		setup func(t *testing.T, s *servertest.Server)
	}{
		{"fresh server with no apikit admin yet", func(*testing.T, *servertest.Server) {}},
		{"apikit admins and a team Admin exist already", func(t *testing.T, s *servertest.Server) {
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
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := servertest.New(t)
			tc.setup(t, s)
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
		})
	}
}

package server_test

import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

const adminTokenOnly = "only the admin token may call this endpoint"

// everyScope is apikit's eight built-in scopes and Outpost's eight.
var everyScope = append([]string{
	"users:read", "orgs:read", "orgs:write", "keys:read", "keys:manage", "tokens:read", "tokens:manage", "tokens:write",
}, servertest.OutpostScopes...)

// dumpTables renders every row of apikit's users, orgs and org_members.
func dumpTables(t *testing.T, db *sql.DB) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT id, username, email, role, status, updated_at FROM users ORDER BY id`,
		`SELECT id, name, slug, status, updated_at FROM orgs ORDER BY id`,
		`SELECT org_id, user_id FROM org_members ORDER BY org_id, user_id`,
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]sql.NullString, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&b, vals)
		}
		rows.Close()
	}
	return b.String()
}

type route struct{ method, path string }

func apikitAdminRoutes(userID, keyID, tokenID, orgID, teamID, nonMemberID string) []route {
	u := "/api/v1/users/" + userID
	o := "/api/v1/orgs/" + orgID
	return []route{
		{http.MethodPost, "/api/v1/users"},
		{http.MethodGet, "/api/v1/users"},
		{http.MethodGet, u},
		{http.MethodPatch, u},
		{http.MethodPost, u + "/promote"},
		{http.MethodPost, u + "/demote"},
		{http.MethodPost, u + "/block"},
		{http.MethodPost, u + "/unblock"},
		{http.MethodGet, u + "/keys"},
		{http.MethodDelete, u + "/keys/" + keyID},
		{http.MethodGet, u + "/tokens"},
		{http.MethodPost, u + "/tokens"},
		{http.MethodDelete, u + "/tokens/" + tokenID},
		{http.MethodPost, "/api/v1/orgs"},
		{http.MethodGet, "/api/v1/orgs"},
		{http.MethodPatch, o},
		{http.MethodPost, o + "/block"},
		{http.MethodPost, o + "/unblock"},
		{http.MethodPut, "/api/v1/orgs/" + teamID + "/members/" + nonMemberID},
		{http.MethodDelete, o + "/members/" + userID},
		{http.MethodDelete, o},
		{http.MethodDelete, u},
	}
}

func TestApikitAdminRoutes_AdminTokenOnly(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	_, memberKey := s.MakeMember(t, "mem")

	// The users and the organization the routes name.
	scratchID, scratchKey := s.SignIn(t, "scratch", "scratch@example.com")
	s.CreatePAT(t, scratchKey, "users:read")
	var keyID, tokenID string
	if err := s.DB().SqlDB.QueryRow(`SELECT key_id FROM api_keys WHERE user_id = ? AND revoked_at IS NULL`, scratchID).Scan(&keyID); err != nil {
		t.Fatal(err)
	}
	if err := s.DB().SqlDB.QueryRow(`SELECT token_id FROM pats WHERE user_id = ?`, scratchID).Scan(&tokenID); err != nil {
		t.Fatal(err)
	}
	created := s.Do(t, http.MethodPost, "/api/v1/orgs", s.AdminToken, map[string]any{"name": "scratch", "slug": "scratch"})
	if created.Status != http.StatusCreated {
		t.Fatalf("creating a scratch organization: status %d: %s", created.Status, created.Body)
	}
	var org struct {
		ID string `json:"id"`
	}
	created.JSON(t, &org)
	nonMemberID, _ := s.SignIn(t, "joiner", "joiner@example.com")
	routes := apikitAdminRoutes(scratchID, keyID, tokenID, org.ID, s.TeamID(), nonMemberID)

	callers := []struct{ name, credential string }{
		{"an Admin's API key", adminKey},
		{"a Member's API key", memberKey},
		{"an Admin's PAT with every scope", s.CreatePAT(t, adminKey, everyScope...)},
		{"a Member's PAT", s.CreatePAT(t, memberKey, everyScope...)},
	}
	for _, c := range callers {
		for _, r := range routes {
			before := dumpTables(t, s.DB().SqlDB)
			got := s.Do(t, r.method, r.path, c.credential, map[string]any{})
			if got.Status != http.StatusForbidden || got.ErrorMessage() != adminTokenOnly {
				t.Fatalf("%s %s with %s: got %d %q, want 403 %q", r.method, r.path, c.name, got.Status, got.ErrorMessage(), adminTokenOnly)
			}
			if after := dumpTables(t, s.DB().SqlDB); after != before {
				t.Fatalf("%s %s with %s changed users, orgs or memberships", r.method, r.path, c.name)
			}
		}
	}
	// A refusal passes through apikit's middleware, and an id with an
	// encoded slash, which Echo routes on the raw path, is still refused.
	encoded := s.Do(t, http.MethodPost, "/api/v1/users/"+scratchID+"%2F/promote", adminKey, map[string]any{})
	if encoded.Status != http.StatusForbidden || encoded.ErrorMessage() != adminTokenOnly {
		t.Fatalf("POST /api/v1/users/{id}%%2F/promote with an Admin's API key: got %d %q, want 403 %q", encoded.Status, encoded.ErrorMessage(), adminTokenOnly)
	}
	if encoded.Header.Get("X-Request-ID") == "" {
		t.Fatal("the refusal carries no X-Request-ID: apikit's middleware did not run")
	}
	for _, r := range routes {
		if got := s.Do(t, r.method, r.path, "", map[string]any{}); got.Status != http.StatusUnauthorized {
			t.Fatalf("%s %s with no credential: status %d, want 401", r.method, r.path, got.Status)
		}
	}

	if got := s.Do(t, http.MethodGet, "/api/v1/orgs/"+s.TeamID(), memberKey, nil); got.Status != http.StatusOK {
		t.Fatalf("a Member reading the team's organization: status %d: %s", got.Status, got.Body)
	}
	if got := s.Do(t, http.MethodGet, "/api/v1/orgs/"+s.TeamID()+"/members", memberKey, nil); got.Status != http.StatusOK {
		t.Fatalf("a Member listing the organization's members: status %d: %s", got.Status, got.Body)
	}

	for _, r := range routes {
		got := s.Do(t, r.method, r.path, s.AdminToken, map[string]any{})
		if got.ErrorMessage() == adminTokenOnly {
			t.Fatalf("%s %s with the admin token was refused", r.method, r.path)
		}
		switch {
		case r.method == http.MethodGet && r.path == "/api/v1/users" && got.Status != http.StatusOK:
			t.Fatalf("GET /api/v1/users with the admin token: status %d: %s", got.Status, got.Body)
		case r.method == http.MethodPut && (got.Status < 200 || got.Status >= 300):
			t.Fatalf("adding a non-member to the team with the admin token: status %d: %s", got.Status, got.Body)
		}
	}
	listed := false
	for _, m := range getTeam(t, s, s.AdminToken).Members {
		listed = listed || m.ID == nonMemberID
	}
	if !listed {
		t.Fatal("the user the admin token added to the team's organization is not listed by GET /api/v1/team")
	}
}

package server_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

func countTokens(t *testing.T, s *servertest.Server, key string) int {
	t.Helper()
	r := s.Do(t, http.MethodGet, "/api/v1/user/tokens", key, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET /api/v1/user/tokens: status %d: %s", r.Status, r.Body)
	}
	var list []map[string]any
	r.JSON(t, &list)
	return len(list)
}

func TestScopes_RegisteredOnTokens(t *testing.T) {
	s := servertest.New(t)
	_, memberKey := s.MakeMember(t, "mem")
	rows := [][]string{slices.Clone(servertest.OutpostScopes)}
	for _, sc := range servertest.OutpostScopes {
		rows = append(rows, []string{sc})
	}
	for _, row := range rows {
		t.Run(strings.Join(row, ","), func(t *testing.T) {
			r := s.Do(t, http.MethodPost, "/api/v1/user/tokens", memberKey, map[string]any{"name": "t", "permissions": row})
			if r.Status != http.StatusCreated {
				t.Fatalf("status %d, want 201: %s", r.Status, r.Body)
			}
			var tok struct {
				Permissions []string `json:"permissions"`
			}
			r.JSON(t, &tok)
			got, want := slices.Sorted(slices.Values(tok.Permissions)), slices.Sorted(slices.Values(row))
			if !slices.Equal(got, want) {
				t.Fatalf("permissions %v, want %v", got, want)
			}
		})
	}
}

func TestScopes_UnknownScopeRefused(t *testing.T) {
	s := servertest.New(t)
	_, memberKey := s.MakeMember(t, "mem")
	cases := []struct {
		permissions []string
		unknown     string
	}{
		{[]string{"tasks:write"}, "tasks:write"},
		{[]string{"team:delete"}, "team:delete"},
		{[]string{"items:read", "teams:admin"}, "teams:admin"},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.permissions, ","), func(t *testing.T) {
			before := countTokens(t, s, memberKey)
			r := s.Do(t, http.MethodPost, "/api/v1/user/tokens", memberKey, map[string]any{"name": "t", "permissions": tc.permissions})
			if r.Status != http.StatusBadRequest || !strings.Contains(r.ErrorMessage(), "unknown permission: "+tc.unknown) {
				t.Fatalf("got %d %q, want 400 unknown permission: %s", r.Status, r.ErrorMessage(), tc.unknown)
			}
			if after := countTokens(t, s, memberKey); after != before {
				t.Fatalf("tokens went from %d to %d", before, after)
			}
		})
	}
}

func TestScopes_EndpointNeedsItsScope(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	type endpoint struct {
		name   string
		scope  string
		method string
		path   func(t *testing.T) string
		body   any
	}
	newInvite := func(t *testing.T) string { return s.CreateInvite(t, s.AdminToken, "member").ID }
	var n int
	newMember := func(t *testing.T) string {
		n++
		id, _ := s.MakeMember(t, "scoped-"+string(rune('a'+n)))
		return id
	}
	newAccount := func(t *testing.T) string { return created(t, s, "/api/v1/me/accounts", adminKey, "subscription") }
	newTeamKey := func(t *testing.T) string { return created(t, s, "/api/v1/team/keys", adminKey, "api_key") }
	newOwnSecret := func(t *testing.T) string {
		return "/api/v1/me/secrets/" + setSecret(t, s, "/api/v1/me/secrets", adminKey)
	}
	newTeamSecret := func(t *testing.T) string {
		return "/api/v1/team/secrets/" + setSecret(t, s, "/api/v1/team/secrets", adminKey)
	}
	secretBody := map[string]any{"value": "scoped-value"}
	accountBody := map[string]any{"agent": "codex", "kind": "api_key", "name": "scoped", "credential": "sk-scoped"}
	keyBody := map[string]any{"agent": "codex", "name": "scoped", "credential": "sk-scoped"}
	endpoints := []endpoint{
		{"list the team", "team:read", http.MethodGet, func(*testing.T) string { return "/api/v1/team" }, nil},
		{"connect an account", "me:manage", http.MethodPost, func(*testing.T) string { return "/api/v1/me/accounts" }, accountBody},
		{"list own accounts", "me:manage", http.MethodGet, func(*testing.T) string { return "/api/v1/me/accounts" }, nil},
		{"remove an own account", "me:manage", http.MethodDelete, func(t *testing.T) string { return "/api/v1/me/accounts/" + newAccount(t) }, nil},
		{"preview a session", "me:manage", http.MethodGet, func(t *testing.T) string {
			newAccount(t)
			return "/api/v1/me/session-preview?agent=codex"
		}, nil},
		{"set an own secret", "me:manage", http.MethodPut, func(*testing.T) string { return "/api/v1/me/secrets/SCOPED" }, secretBody},
		{"list own secrets", "me:manage", http.MethodGet, func(*testing.T) string { return "/api/v1/me/secrets" }, nil},
		{"delete an own secret", "me:manage", http.MethodDelete, newOwnSecret, nil},
		{"set a team secret", "team:admin", http.MethodPut, func(*testing.T) string { return "/api/v1/team/secrets/SCOPED" }, secretBody},
		{"list team secrets", "team:admin", http.MethodGet, func(*testing.T) string { return "/api/v1/team/secrets" }, nil},
		{"delete a team secret", "team:admin", http.MethodDelete, newTeamSecret, nil},
		{"add a team key", "team:admin", http.MethodPost, func(*testing.T) string { return "/api/v1/team/keys" }, keyBody},
		{"list team keys", "team:read", http.MethodGet, func(*testing.T) string { return "/api/v1/team/keys" }, nil},
		{"remove a team key", "team:admin", http.MethodDelete, func(t *testing.T) string { return "/api/v1/team/keys/" + newTeamKey(t) }, nil},
		{"create an invite", "team:admin", http.MethodPost, func(*testing.T) string { return "/api/v1/team/invites" }, map[string]any{}},
		{"list invites", "team:admin", http.MethodGet, func(*testing.T) string { return "/api/v1/team/invites" }, nil},
		{"revoke an invite", "team:admin", http.MethodDelete, func(t *testing.T) string { return "/api/v1/team/invites/" + newInvite(t) }, nil},
		{"set a role", "team:admin", http.MethodPatch, func(t *testing.T) string { return "/api/v1/team/members/" + newMember(t) }, map[string]any{"role": "admin"}},
		{"remove a member", "team:admin", http.MethodDelete, func(t *testing.T) string { return "/api/v1/team/members/" + newMember(t) }, nil},
		{"read the audit log", "team:admin", http.MethodGet, func(*testing.T) string { return "/api/v1/team/audit" }, nil},
	}
	for _, e := range endpoints {
		t.Run(e.name, func(t *testing.T) {
			path := e.path(t)
			without := s.CreatePAT(t, adminKey, servertest.ScopesBut(e.scope)...)
			invites, members := snapshot(t, s)
			accounts, secrets := storedAccounts(t, s), storedSecrets(t, s)
			r := s.Do(t, e.method, path, without, e.body)
			if r.Status != http.StatusForbidden || r.ErrorMessage() != "insufficient permissions" {
				t.Fatalf("without %s: got %d %q, want 403 insufficient permissions", e.scope, r.Status, r.ErrorMessage())
			}
			if i, m := snapshot(t, s); i != invites || m != members {
				t.Fatal("the refused call changed the invites or the members")
			}
			if a := storedAccounts(t, s); a != accounts {
				t.Fatal("the refused call changed the accounts or the team keys")
			}
			if sec := storedSecrets(t, s); sec != secrets {
				t.Fatal("the refused call changed the secrets")
			}
			with := s.CreatePAT(t, adminKey, e.scope)
			if r := s.Do(t, e.method, path, with, e.body); r.Status < 200 || r.Status >= 300 {
				t.Fatalf("with %s: status %d: %s", e.scope, r.Status, r.Body)
			}
		})
	}
}

// created adds an account or a team key with the kind through the
// credential and returns its id.
func created(t *testing.T, s *servertest.Server, path, credential, kind string) string {
	t.Helper()
	r := s.Do(t, http.MethodPost, path, credential, map[string]any{
		"agent": "codex", "kind": kind, "name": "fixture", "credential": "sk-fixture",
	})
	if r.Status != http.StatusCreated {
		t.Fatalf("POST %s: status %d: %s", path, r.Status, r.Body)
	}
	var a struct {
		ID string `json:"id"`
	}
	r.JSON(t, &a)
	return a.ID
}

// setSecret sets a secret of a new name at base through the credential and
// returns the name.
func setSecret(t *testing.T, s *servertest.Server, base, credential string) string {
	t.Helper()
	secretSeq++
	name := fmt.Sprintf("FIXTURE_%d", secretSeq)
	r := s.Do(t, http.MethodPut, base+"/"+name, credential, map[string]any{"value": "fixture-value"})
	if r.Status != http.StatusNoContent {
		t.Fatalf("PUT %s/%s: status %d: %s", base, name, r.Status, r.Body)
	}
	return name
}

var secretSeq int

// storedSecrets renders every stored secret, its sealed value included.
func storedSecrets(t *testing.T, s *servertest.Server) string {
	t.Helper()
	rows, err := s.DB().SqlDB.Query(`SELECT id, scope, owner_id, name, hex(sealed), updated_at FROM outpost_secrets ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var f [6]string
		if err := rows.Scan(&f[0], &f[1], &f[2], &f[3], &f[4], &f[5]); err != nil {
			t.Fatal(err)
		}
		b.WriteString(strings.Join(f[:], "|") + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// storedAccounts renders every stored account and team key, without their
// sealed credentials.
func storedAccounts(t *testing.T, s *servertest.Server) string {
	t.Helper()
	rows, err := s.DB().SqlDB.Query(`SELECT id, owner_id, agent, kind, name FROM outpost_agent_accounts ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var id, owner, agent, kind, name string
		if err := rows.Scan(&id, &owner, &agent, &kind, &name); err != nil {
			t.Fatal(err)
		}
		b.WriteString(strings.Join([]string{id, owner, agent, kind, name}, "|") + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestOutpostEndpoints_RequireCredential(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	targetID, targetKey := s.MakeMember(t, "target")
	pending := s.CreateInvite(t, adminKey, "member")
	accountID := created(t, s, "/api/v1/me/accounts", targetKey, "api_key")
	teamKeyID := created(t, s, "/api/v1/team/keys", adminKey, "api_key")
	ownSecret := setSecret(t, s, "/api/v1/me/secrets", targetKey)
	teamSecret := setSecret(t, s, "/api/v1/team/secrets", adminKey)
	secretBody := map[string]any{"value": "x-value"}
	accountBody := map[string]any{"agent": "codex", "kind": "api_key", "name": "x", "credential": "sk-x"}
	keyBody := map[string]any{"agent": "codex", "name": "x", "credential": "sk-x"}

	// A revoked API key: signing in again revokes the earlier key.
	_, revokedKey := s.SignIn(t, "rev", "rev@example.com")
	s.SignIn(t, "rev", "rev@example.com")
	// An API key whose expiry has passed.
	expiring := s.SignInRequest(t, "exp", "exp@example.com")
	var exp servertest.SignInAnswer
	expiring.JSON(t, &exp)
	past := time.Now().UTC().Add(-time.Hour).Format("2006-01-02T15:04:05Z")
	if _, err := s.DB().SqlDB.Exec(`UPDATE api_keys SET expires_at = ? WHERE key_id = ?`, past, exp.APIKey.KeyID); err != nil {
		t.Fatal(err)
	}
	// A revoked PAT.
	patOwnerID, patOwnerKey := s.SignIn(t, "pat", "pat@example.com")
	revokedPAT := s.CreatePAT(t, patOwnerKey, servertest.OutpostScopes...)
	if _, err := s.DB().SqlDB.Exec(`UPDATE pats SET revoked_at = ? WHERE user_id = ?`, past, patOwnerID); err != nil {
		t.Fatal(err)
	}

	credentials := []struct{ name, credential string }{
		{"no Authorization header", ""},
		{"a malformed token", "not-a-token"},
		{"a revoked API key", revokedKey},
		{"an expired API key", exp.APIKey.Key},
		{"a revoked PAT", revokedPAT},
	}
	routes := []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/v1/team", nil},
		{http.MethodPost, "/api/v1/team/invites", map[string]any{}},
		{http.MethodGet, "/api/v1/team/invites", nil},
		{http.MethodDelete, "/api/v1/team/invites/" + pending.ID, nil},
		{http.MethodPost, "/api/v1/invites/" + pending.Token + "/accept", nil},
		{http.MethodPatch, "/api/v1/team/members/" + targetID, map[string]any{"role": "admin"}},
		{http.MethodDelete, "/api/v1/team/members/" + targetID, nil},
		{http.MethodPost, "/api/v1/me/accounts", accountBody},
		{http.MethodGet, "/api/v1/me/accounts", nil},
		{http.MethodDelete, "/api/v1/me/accounts/" + accountID, nil},
		{http.MethodGet, "/api/v1/me/session-preview?agent=codex", nil},
		{http.MethodPost, "/api/v1/team/keys", keyBody},
		{http.MethodGet, "/api/v1/team/keys", nil},
		{http.MethodDelete, "/api/v1/team/keys/" + teamKeyID, nil},
		{http.MethodPut, "/api/v1/me/secrets/" + ownSecret, secretBody},
		{http.MethodGet, "/api/v1/me/secrets", nil},
		{http.MethodDelete, "/api/v1/me/secrets/" + ownSecret, nil},
		{http.MethodPut, "/api/v1/team/secrets/" + teamSecret, secretBody},
		{http.MethodGet, "/api/v1/team/secrets", nil},
		{http.MethodDelete, "/api/v1/team/secrets/" + teamSecret, nil},
		{http.MethodGet, "/api/v1/team/audit", nil},
	}
	for _, c := range credentials {
		for _, rt := range routes {
			t.Run(c.name+" "+rt.method+" "+rt.path, func(t *testing.T) {
				invites, members := snapshot(t, s)
				accounts, secrets := storedAccounts(t, s), storedSecrets(t, s)
				r := s.Do(t, rt.method, rt.path, c.credential, rt.body)
				var env struct {
					Error struct {
						Code int `json:"code"`
					} `json:"error"`
				}
				r.JSON(t, &env)
				if r.Status != http.StatusUnauthorized || env.Error.Code != http.StatusUnauthorized {
					t.Fatalf("got %d %s, want 401 in the error envelope", r.Status, r.Body)
				}
				if i, m := snapshot(t, s); i != invites || m != members {
					t.Fatal("the refused call changed the invites or the members")
				}
				if a := storedAccounts(t, s); a != accounts {
					t.Fatal("the refused call changed the accounts or the team keys")
				}
				if sec := storedSecrets(t, s); sec != secrets {
					t.Fatal("the refused call changed the secrets")
				}
			})
		}
	}
}

package servertest

import (
	"database/sql"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// MillisUTC matches an RFC 3339 UTC time with milliseconds, the times of
// accounts, team keys, secrets and audit entries.
var MillisUTC = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$`)

// Account is an agent account or a team key as the API answers it.
type Account struct {
	ID        string `json:"id"`
	Agent     string `json:"agent"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
}

// AccountCredential is the credential ConnectAccount sends for an account
// of the name.
func AccountCredential(name string) string { return "credential-" + name }

// TeamKeyCredential is the credential AddTeamKey sends for a team key of the
// agent and name.
func TeamKeyCredential(agent, name string) string { return "sk-" + agent + "-" + name }

// ConnectAccount connects an agent account with AccountCredential(name) for
// the holder of the credential, and fails the test unless it is created.
func (s *Server) ConnectAccount(t testing.TB, credential, agent, kind, name string) Account {
	t.Helper()
	return s.created(t, "/api/v1/me/accounts", credential, map[string]any{
		"agent": agent, "kind": kind, "name": name, "credential": AccountCredential(name),
	})
}

// AddTeamKey adds a team key with TeamKeyCredential(agent, name) through
// the credential, and fails the test unless it is created.
func (s *Server) AddTeamKey(t testing.TB, credential, agent, name string) Account {
	t.Helper()
	return s.created(t, "/api/v1/team/keys", credential, map[string]any{
		"agent": agent, "name": name, "credential": TeamKeyCredential(agent, name),
	})
}

func (s *Server) created(t testing.TB, path, credential string, body map[string]any) Account {
	t.Helper()
	r := s.Do(t, http.MethodPost, path, credential, body)
	if r.Status != http.StatusCreated {
		t.Fatalf("POST %s %q: status %d: %s", path, body["name"], r.Status, r.Body)
	}
	var a Account
	r.JSON(t, &a)
	if a.ID == "" {
		t.Fatalf("POST %s: no id in %s", path, r.Body)
	}
	return a
}

// SetSecret sets the secret at base/name, base being /api/v1/me/secrets or
// /api/v1/team/secrets, to the value through the credential, and fails the
// test unless it answers 204 with an empty body.
func (s *Server) SetSecret(t testing.TB, credential, base, name, value string) {
	t.Helper()
	r := s.Do(t, http.MethodPut, base+"/"+name, credential, map[string]any{"value": value})
	if r.Status != http.StatusNoContent || len(r.Body) != 0 {
		t.Fatalf("PUT %s/%s: got %d %q, want 204 with an empty body", base, name, r.Status, r.Body)
	}
}

// StoredSecrets renders every stored secret row, its sealed value included,
// so that any change to the secrets shows.
func (s *Server) StoredSecrets(t testing.TB) string {
	t.Helper()
	return renderRows(t, s.DB().SqlDB, `SELECT id, scope, owner_id, name, hex(sealed), updated_at, updated_by
		FROM outpost_secrets ORDER BY rowid`)
}

// StoredState renders the invites, the members and their roles, their API
// keys, the agent accounts and team keys, and the secrets, sealed values
// included, so that any change to them shows.
func (s *Server) StoredState(t testing.TB) string {
	t.Helper()
	db := s.DB().SqlDB
	return strings.Join([]string{
		renderRows(t, db, `SELECT id, role, revoked_at, used_at, used_by FROM outpost_invites ORDER BY rowid`),
		renderRows(t, db, `SELECT org_id, user_id FROM org_members ORDER BY rowid`),
		renderRows(t, db, `SELECT id, role FROM users ORDER BY id`),
		renderRows(t, db, `SELECT key_id, revoked_at FROM api_keys ORDER BY rowid`),
		renderRows(t, db, `SELECT id, owner_id, agent, kind, name, hex(sealed), created_at, created_by
			FROM outpost_agent_accounts ORDER BY rowid`),
		s.StoredSecrets(t),
	}, "--\n")
}

// renderRows renders the rows a query answers, one line each, NULL as "".
func renderRows(t testing.TB, db *sql.DB, query string) string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for rows.Next() {
		values := make([]sql.NullString, len(cols))
		dest := make([]any, len(cols))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		for _, v := range values {
			b.WriteString(v.String + "|")
		}
		b.WriteString("\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

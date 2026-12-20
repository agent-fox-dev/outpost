package servertest

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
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

// ConnectAccountCredential connects an agent account with the credential
// given for the holder of memberKey, as ConnectAccount does with its
// fixed one.
func (s *Server) ConnectAccountCredential(t testing.TB, memberKey, agent, kind, name, credential string) Account {
	t.Helper()
	return s.created(t, "/api/v1/me/accounts", memberKey, map[string]any{
		"agent": agent, "kind": kind, "name": name, "credential": credential,
	})
}

// CodexJWT is a JWT of the claims, signed with nothing a test checks.
func CodexJWT(claims map[string]any) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return enc(map[string]any{"alg": "RS256", "typ": "JWT"}) + "." + enc(claims) + ".c2lnbmF0dXJl"
}

// CodexEmail and CodexAuthClaim are the claims of CodexAuthJSON's id
// token that the container's synthesized id token copies.
const CodexEmail = "member@example.test"

// CodexAuthClaim is the https://api.openai.com/auth claim of
// CodexAuthJSON's id token.
var CodexAuthClaim = map[string]any{"chatgpt_plan_type": "plus", "chatgpt_account_id": "chatgpt-account"}

// CodexAuthJSON is the auth.json of a Codex ChatGPT login whose access
// token expires at expires: tokens of its own, an id token with an email
// and an https://api.openai.com/auth claim, and an account id.
func CodexAuthJSON(t testing.TB, expires time.Time) string {
	t.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	id := hex.EncodeToString(b)
	auth, err := json.Marshal(map[string]any{
		"OPENAI_API_KEY": nil,
		"tokens": map[string]any{
			"id_token": CodexJWT(map[string]any{"iss": "https://auth.openai.com", "aud": "codex-" + id, "exp": expires.Unix(),
				"email": CodexEmail, "https://api.openai.com/auth": CodexAuthClaim}),
			"access_token":  CodexJWT(map[string]any{"exp": expires.Unix(), "jti": "access-" + id}),
			"refresh_token": "refresh-" + id,
			"account_id":    "account-" + id,
		},
		"last_refresh": time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(auth)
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

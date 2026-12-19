package accounts_test

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

var millisUTC = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$`)

// account is an account or a team key as the API answers it.
type account struct {
	ID        string `json:"id"`
	Agent     string `json:"agent"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
}

func randomCredential(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return "cred-" + hex.EncodeToString(b)
}

// connect connects an account through the credential and fails the test
// unless it is created.
func connect(t *testing.T, s *servertest.Server, credential, agent, kind, name string) account {
	t.Helper()
	r := s.Do(t, http.MethodPost, "/api/v1/me/accounts", credential, map[string]any{
		"agent": agent, "kind": kind, "name": name, "credential": randomCredential(t),
	})
	if r.Status != http.StatusCreated {
		t.Fatalf("connecting %s %s %q: status %d: %s", agent, kind, name, r.Status, r.Body)
	}
	var a account
	r.JSON(t, &a)
	return a
}

// listAccounts lists the caller's accounts, failing the test on anything
// but 200, and returns them with each element's raw fields.
func listAccounts(t *testing.T, s *servertest.Server, credential string) ([]account, []map[string]any) {
	t.Helper()
	r := s.Do(t, http.MethodGet, "/api/v1/me/accounts", credential, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET /api/v1/me/accounts: status %d: %s", r.Status, r.Body)
	}
	var typed struct {
		Accounts []account `json:"accounts"`
	}
	r.JSON(t, &typed)
	var raw struct {
		Accounts []map[string]any `json:"accounts"`
	}
	r.JSON(t, &raw)
	if typed.Accounts == nil {
		t.Fatalf("GET /api/v1/me/accounts: no accounts array in %s", r.Body)
	}
	return typed.Accounts, raw.Accounts
}

func ids(as []account) []string {
	out := []string{}
	for _, a := range as {
		out = append(out, a.ID)
	}
	return out
}

func names(as []account) []string {
	out := []string{}
	for _, a := range as {
		out = append(out, a.Name)
	}
	return out
}

func countRows(t *testing.T, s *servertest.Server, where string) int {
	t.Helper()
	var n int
	if err := s.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM outpost_agent_accounts WHERE ` + where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func countAccounts(t *testing.T, s *servertest.Server) int {
	t.Helper()
	return countRows(t, s, "1 = 1")
}

func keysOf(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

var accountFields = []string{"agent", "created_at", "id", "kind", "name"}

func TestConnectAccount_StoresAndHidesCredential(t *testing.T) {
	s := servertest.New(t)
	ownerID, key := s.MakeMember(t, "ann")
	for _, agent := range []string{"claude-code", "codex"} {
		for _, kind := range []string{"subscription", "api_key"} {
			t.Run(agent+" "+kind, func(t *testing.T) {
				cred := randomCredential(t)
				name := "my " + agent + " " + kind
				r := s.Do(t, http.MethodPost, "/api/v1/me/accounts", key, map[string]any{
					"agent": agent, "kind": kind, "name": name, "credential": cred,
				})
				if r.Status != http.StatusCreated {
					t.Fatalf("status %d, want 201: %s", r.Status, r.Body)
				}
				var raw map[string]any
				r.JSON(t, &raw)
				if got := keysOf(raw); !slices.Equal(got, accountFields) {
					t.Fatalf("answer fields %v, want exactly %v", got, accountFields)
				}
				if raw["agent"] != agent || raw["kind"] != kind || raw["name"] != name {
					t.Fatalf("answer %v, want agent %s, kind %s, name %q", raw, agent, kind, name)
				}
				if at, _ := raw["created_at"].(string); !millisUTC.MatchString(at) {
					t.Fatalf("created_at %q, want RFC 3339 UTC with milliseconds", raw["created_at"])
				}
				if strings.Contains(string(r.Body), cred) {
					t.Fatalf("the answer holds the credential: %s", r.Body)
				}

				var owner string
				var sealed []byte
				if err := s.DB().SqlDB.QueryRow(
					`SELECT owner_id, sealed FROM outpost_agent_accounts WHERE id = ?`, raw["id"],
				).Scan(&owner, &sealed); err != nil {
					t.Fatalf("reading the stored account: %v", err)
				}
				if owner != ownerID {
					t.Fatalf("owner_id %q, want the caller %q", owner, ownerID)
				}
				if bytes.Equal(sealed, []byte(cred)) || bytes.Contains(sealed, []byte(cred)) {
					t.Fatal("the credential is stored as it was sent")
				}
				opened, err := s.Vault().Open(sealed)
				if err != nil {
					t.Fatalf("the stored value does not open under the server's key: %v", err)
				}
				if string(opened) != cred {
					t.Fatalf("the stored value opens to %q, want the credential", opened)
				}
			})
		}
	}
}

func TestConnectAccount_RejectsBadFields(t *testing.T) {
	s := servertest.New(t)
	_, key := s.MakeMember(t, "ann")
	body := func(change map[string]any) []byte {
		b := map[string]any{"agent": "codex", "kind": "api_key", "name": "work", "credential": "sk-1"}
		for k, v := range change {
			if v == nil {
				delete(b, k)
				continue
			}
			b[k] = v
		}
		out, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	const (
		badBody       = "body must be a JSON object"
		badAgent      = "agent must be claude-code or codex"
		badKind       = "kind must be subscription or api_key"
		badName       = "name must be 1 to 64 characters"
		badCredential = "credential must be 1 to 16384 bytes"
	)
	refused := []struct {
		name    string
		body    []byte
		message string
	}{
		{"agent gpt", body(map[string]any{"agent": "gpt"}), badAgent},
		{"no agent", body(map[string]any{"agent": nil}), badAgent},
		{"agent not a string", body(map[string]any{"agent": 5}), badAgent},
		{"kind token", body(map[string]any{"kind": "token"}), badKind},
		{"no kind", body(map[string]any{"kind": nil}), badKind},
		{"empty name", body(map[string]any{"name": ""}), badName},
		{"name of 65 ASCII characters", body(map[string]any{"name": strings.Repeat("a", 65)}), badName},
		{"name of 65 é", body(map[string]any{"name": strings.Repeat("é", 65)}), badName},
		{"empty credential", body(map[string]any{"credential": ""}), badCredential},
		{"credential of 16385 bytes", body(map[string]any{"credential": strings.Repeat("c", 16385)}), badCredential},
		{"credential of 16384 é", body(map[string]any{"credential": strings.Repeat("é", 16384)}), badCredential},
		{"agent checked before the other fields", body(map[string]any{"agent": "gpt", "kind": "token", "name": ""}), badAgent},
		{"not JSON", []byte(`{"agent": "codex",`), badBody},
		{"null", []byte(`null`), badBody},
		{"an array", []byte(`[]`), badBody},
		{"a string", []byte(`"x"`), badBody},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			r := s.DoRaw(t, http.MethodPost, "/api/v1/me/accounts", key, tc.body)
			if r.Status != http.StatusBadRequest || r.ErrorMessage() != tc.message {
				t.Fatalf("got %d %q, want 400 %q", r.Status, r.ErrorMessage(), tc.message)
			}
			if n := countAccounts(t, s); n != 0 {
				t.Fatalf("%d accounts stored, want none", n)
			}
		})
	}

	accepted := []struct {
		name string
		body []byte
	}{
		{"name of 64 ASCII characters", body(map[string]any{"name": strings.Repeat("a", 64)})},
		{"name of 64 é", body(map[string]any{"name": strings.Repeat("é", 64)})},
		{"credential of 16384 bytes", body(map[string]any{"credential": strings.Repeat("c", 16384)})},
		{"credential of 8192 é", body(map[string]any{"credential": strings.Repeat("é", 8192)})},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			before := countAccounts(t, s)
			r := s.DoRaw(t, http.MethodPost, "/api/v1/me/accounts", key, tc.body)
			if r.Status != http.StatusCreated {
				t.Fatalf("status %d, want 201: %s", r.Status, r.Body)
			}
			if after := countAccounts(t, s); after != before+1 {
				t.Fatalf("accounts went from %d to %d, want one more", before, after)
			}
		})
	}
}

func TestListAccounts_OnlyTheCallersOwn(t *testing.T) {
	s := servertest.New(t)
	_, keyA := s.MakeMember(t, "ann")
	_, keyB := s.MakeMember(t, "bob")
	first := connect(t, s, keyA, "codex", "api_key", "first")
	ofB := connect(t, s, keyB, "codex", "subscription", "bob's")
	second := connect(t, s, keyA, "claude-code", "subscription", "second")

	got, raw := listAccounts(t, s, keyA)
	if want := []string{first.ID, second.ID}; !slices.Equal(ids(got), want) {
		t.Fatalf("A's accounts %v, want %v (A's, oldest first)", ids(got), want)
	}
	if got[0] != first || got[1] != second {
		t.Fatalf("A's accounts %+v, want %+v and %+v as connected", got, first, second)
	}
	for _, el := range raw {
		if fields := keysOf(el); !slices.Equal(fields, accountFields) {
			t.Fatalf("listed fields %v, want exactly %v", fields, accountFields)
		}
	}
	if slices.Contains(ids(got), ofB.ID) {
		t.Fatalf("A's list holds B's account %s", ofB.ID)
	}

	gotB, _ := listAccounts(t, s, keyB)
	if want := []string{ofB.ID}; !slices.Equal(ids(gotB), want) {
		t.Fatalf("B's accounts %v, want %v", ids(gotB), want)
	}
}

func TestRemoveAccount(t *testing.T) {
	s := servertest.New(t)
	_, keyA := s.MakeMember(t, "ann")
	_, keyB := s.MakeMember(t, "bob")

	gone := connect(t, s, keyA, "codex", "api_key", "first")
	r := s.Do(t, http.MethodDelete, "/api/v1/me/accounts/"+gone.ID, keyA, nil)
	if r.Status != http.StatusNoContent || len(r.Body) != 0 {
		t.Fatalf("got %d %q, want 204 with an empty body", r.Status, r.Body)
	}
	if got, _ := listAccounts(t, s, keyA); len(got) != 0 {
		t.Fatalf("A still lists %v after the delete", ids(got))
	}
	if n := countAccounts(t, s); n != 0 {
		t.Fatalf("%d accounts stored after the delete, want none", n)
	}

	kept := connect(t, s, keyA, "claude-code", "subscription", "second")
	for _, tc := range []struct{ name, key, id string }{
		{"another member's account", keyB, kept.ID},
		{"an unknown id", keyA, "no-such-account"},
		{"an account already deleted", keyA, gone.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := s.Do(t, http.MethodDelete, "/api/v1/me/accounts/"+tc.id, tc.key, nil)
			if r.Status != http.StatusNotFound || r.ErrorMessage() != "account not found" {
				t.Fatalf("got %d %q, want 404 %q", r.Status, r.ErrorMessage(), "account not found")
			}
			if got, _ := listAccounts(t, s, keyA); !slices.Equal(ids(got), []string{kept.ID}) {
				t.Fatalf("A lists %v, want %v", ids(got), []string{kept.ID})
			}
		})
	}
}

// keyBody is the body of a team key with the agent and name.
func keyBody(agent, name string) map[string]any {
	return map[string]any{"agent": agent, "name": name, "credential": fmt.Sprintf("sk-%s-%s", agent, name)}
}

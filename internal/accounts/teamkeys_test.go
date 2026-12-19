package accounts_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

func listTeamKeys(t *testing.T, s *servertest.Server, credential string) ([]account, []map[string]any) {
	t.Helper()
	r := s.Do(t, http.MethodGet, "/api/v1/team/keys", credential, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET /api/v1/team/keys: status %d: %s", r.Status, r.Body)
	}
	var typed struct {
		Keys []account `json:"keys"`
	}
	r.JSON(t, &typed)
	var raw struct {
		Keys []map[string]any `json:"keys"`
	}
	r.JSON(t, &raw)
	if typed.Keys == nil {
		t.Fatalf("GET /api/v1/team/keys: no keys array in %s", r.Body)
	}
	return typed.Keys, raw.Keys
}

func countTeamKeys(t *testing.T, s *servertest.Server) int {
	t.Helper()
	return countRows(t, s, "owner_id = ''")
}

func TestTeamKeys_AddListRemove(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	_, memberKey := s.MakeMember(t, "ann")

	r := s.Do(t, http.MethodPost, "/api/v1/team/keys", adminKey, keyBody("codex", "ci"))
	if r.Status != http.StatusCreated {
		t.Fatalf("adding ci: status %d, want 201: %s", r.Status, r.Body)
	}
	var raw map[string]any
	r.JSON(t, &raw)
	if got := keysOf(raw); !slices.Equal(got, accountFields) {
		t.Fatalf("answer fields %v, want exactly %v", got, accountFields)
	}
	if raw["agent"] != "codex" || raw["kind"] != "api_key" || raw["name"] != "ci" {
		t.Fatalf("answer %v, want agent codex, kind api_key, name ci", raw)
	}
	if at, _ := raw["created_at"].(string); !servertest.MillisUTC.MatchString(at) {
		t.Fatalf("created_at %q, want RFC 3339 UTC with milliseconds", raw["created_at"])
	}
	if strings.Contains(string(r.Body), keyBody("codex", "ci")["credential"].(string)) {
		t.Fatalf("the answer holds the credential: %s", r.Body)
	}
	ciID, _ := raw["id"].(string)
	var sealed []byte
	if err := s.DB().SqlDB.QueryRow(`SELECT sealed FROM outpost_agent_accounts WHERE id = ? AND owner_id = ''`, ciID).Scan(&sealed); err != nil {
		t.Fatalf("reading the stored team key: %v", err)
	}
	if opened, err := s.Vault().Open(sealed); err != nil || string(opened) != keyBody("codex", "ci")["credential"] {
		t.Fatalf("the stored value opens to %q, %v; want the credential", opened, err)
	}
	s.AddTeamKey(t, adminKey, "claude-code", "nightly")

	keys, rawKeys := listTeamKeys(t, s, memberKey)
	if got := names(keys); !slices.Equal(got, []string{"ci", "nightly"}) {
		t.Fatalf("a member lists %v, want [ci nightly]", got)
	}
	for _, el := range rawKeys {
		if fields := keysOf(el); !slices.Equal(fields, accountFields) {
			t.Fatalf("listed fields %v, want exactly %v", fields, accountFields)
		}
	}

	if r := s.Do(t, http.MethodDelete, "/api/v1/team/keys/"+ciID, adminKey, nil); r.Status != http.StatusNoContent || len(r.Body) != 0 {
		t.Fatalf("removing ci: got %d %q, want 204 with an empty body", r.Status, r.Body)
	}
	if keys, _ := listTeamKeys(t, s, memberKey); !slices.Equal(names(keys), []string{"nightly"}) {
		t.Fatalf("after removing ci the list is %v, want [nightly]", names(keys))
	}

	own := s.ConnectAccount(t, memberKey, "codex", "api_key", "mine")
	for _, tc := range []struct{ name, id string }{
		{"a member's own account", own.ID},
		{"an unknown id", "no-such-key"},
		{"a key already removed", ciID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := s.Do(t, http.MethodDelete, "/api/v1/team/keys/"+tc.id, adminKey, nil)
			if r.Status != http.StatusNotFound || r.ErrorMessage() != "team key not found" {
				t.Fatalf("got %d %q, want 404 %q", r.Status, r.ErrorMessage(), "team key not found")
			}
			if got, _ := listAccounts(t, s, memberKey); !slices.Equal(ids(got), []string{own.ID}) {
				t.Fatalf("the member lists %v, want their account %s", ids(got), own.ID)
			}
			if keys, _ := listTeamKeys(t, s, memberKey); !slices.Equal(names(keys), []string{"nightly"}) {
				t.Fatalf("the team keys are %v, want [nightly]", names(keys))
			}
		})
	}
}

// checkAddAndRemove fails the test unless the credential adds a team key
// and then removes it.
func checkAddAndRemove(t *testing.T, s *servertest.Server, credential string) {
	t.Helper()
	r := s.Do(t, http.MethodPost, "/api/v1/team/keys", credential, keyBody("codex", "added"))
	if r.Status != http.StatusCreated {
		t.Fatalf("adding: status %d, want 201: %s", r.Status, r.Body)
	}
	var added account
	r.JSON(t, &added)
	if r := s.Do(t, http.MethodDelete, "/api/v1/team/keys/"+added.ID, credential, nil); r.Status != http.StatusNoContent {
		t.Fatalf("removing: status %d, want 204: %s", r.Status, r.Body)
	}
}

func TestTeamKeys_RejectsSubscriptionsAndNonAdmins(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	_, memberKey := s.MakeMember(t, "ann")
	adminPAT := s.CreatePAT(t, adminKey, servertest.ScopesBut("team:admin")...)
	existing := s.AddTeamKey(t, adminKey, "codex", "existing")

	with := func(change map[string]any) map[string]any {
		b := keyBody("codex", "new")
		for k, v := range change {
			b[k] = v
		}
		return b
	}
	cases := []struct {
		name       string
		credential string
		method     string
		path       string
		body       any
		status     int
		message    string
	}{
		{"kind subscription", adminKey, http.MethodPost, "/api/v1/team/keys", with(map[string]any{"kind": "subscription"}),
			http.StatusBadRequest, "team keys are API keys; a subscription belongs to its owner"},
		{"agent gpt", adminKey, http.MethodPost, "/api/v1/team/keys", with(map[string]any{"agent": "gpt"}),
			http.StatusBadRequest, "agent must be claude-code or codex"},
		{"empty name", adminKey, http.MethodPost, "/api/v1/team/keys", with(map[string]any{"name": ""}),
			http.StatusBadRequest, "name must be 1 to 64 characters"},
		{"name of 65 characters", adminKey, http.MethodPost, "/api/v1/team/keys", with(map[string]any{"name": strings.Repeat("n", 65)}),
			http.StatusBadRequest, "name must be 1 to 64 characters"},
		{"empty credential", adminKey, http.MethodPost, "/api/v1/team/keys", with(map[string]any{"credential": ""}),
			http.StatusBadRequest, "credential must be 1 to 16384 bytes"},
		{"credential of 16385 bytes", adminKey, http.MethodPost, "/api/v1/team/keys", with(map[string]any{"credential": strings.Repeat("c", 16385)}),
			http.StatusBadRequest, "credential must be 1 to 16384 bytes"},
		{"kind token", adminKey, http.MethodPost, "/api/v1/team/keys", with(map[string]any{"kind": "token"}),
			http.StatusBadRequest, "kind must be subscription or api_key"},
		{"a body that is not an object", adminKey, http.MethodPost, "/api/v1/team/keys", []string{"codex"},
			http.StatusBadRequest, "body must be a JSON object"},
		{"a Member adds", memberKey, http.MethodPost, "/api/v1/team/keys", with(nil),
			http.StatusForbidden, "forbidden"},
		{"an Admin's PAT without team:admin adds", adminPAT, http.MethodPost, "/api/v1/team/keys", with(nil),
			http.StatusForbidden, "insufficient permissions"},
		{"a Member removes", memberKey, http.MethodDelete, "/api/v1/team/keys/" + existing.ID, nil,
			http.StatusForbidden, "forbidden"},
		{"an Admin's PAT without team:admin removes", adminPAT, http.MethodDelete, "/api/v1/team/keys/" + existing.ID, nil,
			http.StatusForbidden, "insufficient permissions"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := s.StoredState(t)
			r := s.Do(t, tc.method, tc.path, tc.credential, tc.body)
			if r.Status != tc.status || r.ErrorMessage() != tc.message {
				t.Fatalf("got %d %q, want %d %q", r.Status, r.ErrorMessage(), tc.status, tc.message)
			}
			if after := s.StoredState(t); after != before {
				t.Fatalf("the refused call changed the stored state:\nbefore %s\nafter %s", before, after)
			}
		})
	}
	if keys, _ := listTeamKeys(t, s, memberKey); !slices.Equal(ids(keys), []string{existing.ID}) {
		t.Fatalf("the team keys are %v, want only %s", ids(keys), existing.ID)
	}

	t.Run("an Admin's PAT with team:admin adds and removes", func(t *testing.T) {
		checkAddAndRemove(t, s, s.CreatePAT(t, adminKey, "team:admin"))
		if keys, _ := listTeamKeys(t, s, memberKey); !slices.Equal(ids(keys), []string{existing.ID}) {
			t.Fatalf("the team keys are %v, want only %s", ids(keys), existing.ID)
		}
	})

	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"no kind", keyBody("codex", "plain")},
		{"kind api_key", with(map[string]any{"kind": "api_key", "name": "typed"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := countTeamKeys(t, s)
			r := s.Do(t, http.MethodPost, "/api/v1/team/keys", adminKey, tc.body)
			if r.Status != http.StatusCreated {
				t.Fatalf("status %d, want 201: %s", r.Status, r.Body)
			}
			var a account
			r.JSON(t, &a)
			if a.Kind != "api_key" {
				t.Fatalf("kind %q, want api_key", a.Kind)
			}
			if after := countTeamKeys(t, s); after != before+1 {
				t.Fatalf("team keys went from %d to %d, want one more", before, after)
			}
		})
	}
}

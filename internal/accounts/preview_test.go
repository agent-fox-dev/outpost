package accounts_test

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// preview fetches the caller's session preview for the agent and fails the
// test unless it answers 200.
func preview(t *testing.T, s *servertest.Server, credential, agent string) (map[string]any, *servertest.Response) {
	t.Helper()
	r := s.Do(t, http.MethodGet, "/api/v1/me/session-preview?agent="+agent, credential, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("preview for %s: status %d, want 200: %s", agent, r.Status, r.Body)
	}
	var body map[string]any
	r.JSON(t, &body)
	return body, r
}

func TestSessionPreview_Account(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	_, keyA := s.MakeMember(t, "ann")
	_, keyB := s.MakeMember(t, "bob")

	teamKeyBody := keyBody("codex", "ci")
	teamKey := addTeamKey(t, s, adminKey, "codex", "ci")
	ownCredential := randomCredential(t)
	r := s.Do(t, http.MethodPost, "/api/v1/me/accounts", keyA, map[string]any{
		"agent": "codex", "kind": "api_key", "name": "ann's key", "credential": ownCredential,
	})
	if r.Status != http.StatusCreated {
		t.Fatalf("connecting A's account: status %d: %s", r.Status, r.Body)
	}
	var own account
	r.JSON(t, &own)

	for _, tc := range []struct {
		name    string
		key     string
		account map[string]any
	}{
		{"own account", keyA, map[string]any{"source": "own", "id": own.ID, "agent": "codex", "kind": "api_key", "name": "ann's key"}},
		{"the team's key", keyB, map[string]any{"source": "team", "id": teamKey.ID, "agent": "codex", "kind": "api_key", "name": "ci"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, r := preview(t, s, tc.key, "codex")
			if !reflect.DeepEqual(body["account"], tc.account) {
				t.Fatalf("account %v, want %v", body["account"], tc.account)
			}
			if secrets, ok := body["secrets"].([]any); !ok || len(secrets) != 0 {
				t.Fatalf("secrets %#v, want an empty array", body["secrets"])
			}
			for _, cred := range []string{ownCredential, teamKeyBody["credential"].(string)} {
				if strings.Contains(string(r.Body), cred) {
					t.Fatalf("the preview holds a credential: %s", r.Body)
				}
			}
		})
	}
}

func TestSessionPreview_NoAccount(t *testing.T) {
	s := servertest.New(t)
	_, keyA := s.MakeMember(t, "ann")
	_, keyB := s.MakeMember(t, "bob")
	own := connect(t, s, keyA, "claude-code", "subscription", "ann's plan")

	r := s.Do(t, http.MethodGet, "/api/v1/me/session-preview?agent=claude-code", keyB, nil)
	if r.Status != http.StatusConflict || r.ErrorMessage() != "connect an account for claude-code" {
		t.Fatalf("B's preview: got %d %q, want 409 %q", r.Status, r.ErrorMessage(), "connect an account for claude-code")
	}
	for _, agent := range []string{"gpt", ""} {
		r := s.Do(t, http.MethodGet, "/api/v1/me/session-preview?agent="+agent, keyB, nil)
		if r.Status != http.StatusBadRequest || r.ErrorMessage() != "agent must be claude-code or codex" {
			t.Fatalf("preview for %q: got %d %q, want 400 %q", agent, r.Status, r.ErrorMessage(), "agent must be claude-code or codex")
		}
	}

	body, _ := preview(t, s, keyA, "claude-code")
	account, _ := body["account"].(map[string]any)
	if account["source"] != "own" || account["id"] != own.ID {
		t.Fatalf("A's preview account %v, want source own and id %s", body["account"], own.ID)
	}
}

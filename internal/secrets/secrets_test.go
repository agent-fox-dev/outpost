package secrets_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/secrets"
	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/testutil/gitrepo"
)

// teamSecrets is the base of the team secret endpoints.
const teamSecrets = "/api/v1/team/secrets"

// secret is a secret as the API lists it. Workspaces is listed for a team
// secret only.
type secret struct {
	Name       string   `json:"name"`
	UpdatedAt  string   `json:"updated_at"`
	Workspaces []string `json:"workspaces"`
}

// list lists the secrets at base, failing the test on anything but 200, and
// returns them with the raw answer.
func list(t *testing.T, s *servertest.Server, credential, base string) ([]secret, *servertest.Response) {
	t.Helper()
	r := s.Do(t, http.MethodGet, base, credential, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("GET %s: status %d: %s", base, r.Status, r.Body)
	}
	var typed struct {
		Secrets []secret `json:"secrets"`
	}
	r.JSON(t, &typed)
	if typed.Secrets == nil {
		t.Fatalf("GET %s: no secrets array in %s", base, r.Body)
	}
	var raw struct {
		Secrets []map[string]any `json:"secrets"`
	}
	r.JSON(t, &raw)
	for _, el := range raw.Secrets {
		var fields []string
		for k := range el {
			fields = append(fields, k)
		}
		slices.Sort(fields)
		want := []string{"name", "updated_at"}
		if base == teamSecrets {
			// A team secret also lists the workspaces it is limited to.
			want = []string{"name", "updated_at", "workspaces"}
		}
		if !slices.Equal(fields, want) {
			t.Fatalf("GET %s: listed fields %v, want exactly %v", base, fields, want)
		}
	}
	return typed.Secrets, r
}

func secretNames(list []secret) []string {
	out := []string{}
	for _, s := range list {
		out = append(out, s.Name)
	}
	return out
}

func TestSetSecret_PersonalAndTeam(t *testing.T) {
	for _, tc := range []struct {
		name string
		base string
		team bool
	}{
		{"a member's personal secrets", "/api/v1/me/secrets", false},
		{"the Admin's team secrets", "/api/v1/team/secrets", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := servertest.New(t)
			memberID, memberKey := s.MakeMember(t, "ann")
			credential, reader := memberKey, memberID
			if tc.team {
				_, credential = s.AdminKey(t)
				reader, _ = s.MakeMember(t, "bob")
			}

			s.SetSecret(t, credential, tc.base, "ZETA", "z-value")
			s.SetSecret(t, credential, tc.base, "ALPHA", "v1-value")
			first, _ := list(t, s, credential, tc.base)
			var t1 string
			for _, sec := range first {
				if sec.Name == "ALPHA" {
					t1 = sec.UpdatedAt
				}
			}
			if !servertest.MillisUTC.MatchString(t1) {
				t.Fatalf("ALPHA's updated_at %q, want RFC 3339 UTC with milliseconds", t1)
			}
			time.Sleep(1100 * time.Millisecond)
			s.SetSecret(t, credential, tc.base, "ALPHA", "v2-value")

			got, r := list(t, s, credential, tc.base)
			if want := []string{"ALPHA", "ZETA"}; !slices.Equal(secretNames(got), want) {
				t.Fatalf("listed %v, want %v (by name, ALPHA once)", secretNames(got), want)
			}
			if !servertest.MillisUTC.MatchString(got[0].UpdatedAt) || got[0].UpdatedAt <= t1 {
				t.Fatalf("ALPHA's updated_at %q after the second PUT, want later than %q", got[0].UpdatedAt, t1)
			}
			for _, value := range []string{"z-value", "v1-value", "v2-value"} {
				if strings.Contains(string(r.Body), value) {
					t.Fatalf("the list holds the value %q: %s", value, r.Body)
				}
			}

			values, err := secrets.ForSession(context.Background(), s.DB().SqlDB, s.Vault(), reader, "")
			if err != nil {
				t.Fatalf("ForSession: %v", err)
			}
			if values["ALPHA"] != "v2-value" || values["ZETA"] != "z-value" {
				t.Fatalf("ForSession gives ALPHA %q and ZETA %q, want v2-value and z-value", values["ALPHA"], values["ZETA"])
			}
		})
	}
}

// valueBody is the JSON body of a secret PUT with the value.
func valueBody(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"value": v})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSetSecret_RejectsBadInput(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	_, memberKey := s.MakeMember(t, "ann")
	const (
		me        = "/api/v1/me/secrets"
		teamBase  = "/api/v1/team/secrets"
		badName   = "name must match ^[A-Z_][A-Z0-9_]{0,63}$"
		badValue  = "value must be 1 to 65536 bytes"
		badBody   = "body must be a JSON object"
		forbidden = "forbidden"
		tooLarge  = "payload too large"
	)
	// A team secret the Member's refused DELETE would otherwise remove.
	s.SetSecret(t, adminKey, teamBase, "X", "team-x")

	value := func(v any) []byte { return valueBody(t, v) }
	ends := []struct{ name, base, key string }{
		{"own", me, memberKey},
		{"team", teamBase, adminKey},
	}
	type refusal struct {
		name    string
		method  string
		path    string
		key     string
		body    []byte
		status  int
		message string
	}
	var refused []refusal
	for _, end := range ends {
		refused = append(refused,
			refusal{end.name + " name gh_token", http.MethodPut, end.base + "/gh_token", end.key, value("v"), 400, badName},
			refusal{end.name + " name 1ABC", http.MethodPut, end.base + "/1ABC", end.key, value("v"), 400, badName},
			refusal{end.name + " name of 65 characters", http.MethodPut, end.base + "/" + strings.Repeat("A", 65), end.key, value("v"), 400, badName},
			refusal{end.name + " name checked before the body", http.MethodPut, end.base + "/gh_token", end.key, []byte(`not json`), 400, badName},
			refusal{end.name + " empty value", http.MethodPut, end.base + "/EMPTY", end.key, value(""), 400, badValue},
			refusal{end.name + " value of 65537 bytes", http.MethodPut, end.base + "/BIG", end.key, value(strings.Repeat("v", 65537)), 400, badValue},
			refusal{end.name + " value of 32769 é", http.MethodPut, end.base + "/BIG", end.key, value(strings.Repeat("é", 32769)), 400, badValue},
			refusal{end.name + " no value", http.MethodPut, end.base + "/NONE", end.key, []byte(`{}`), 400, badValue},
			refusal{end.name + " value not a string", http.MethodPut, end.base + "/NUM", end.key, value(1), 400, badValue},
			refusal{end.name + " body not JSON", http.MethodPut, end.base + "/RAW", end.key, []byte(`{"value": "v",`), 400, badBody},
			refusal{end.name + " body null", http.MethodPut, end.base + "/RAW", end.key, []byte(`null`), 400, badBody},
			refusal{end.name + " body an array", http.MethodPut, end.base + "/RAW", end.key, []byte(`[]`), 400, badBody},
		)
	}
	refused = append(refused,
		refusal{"a Member setting a team secret", http.MethodPut, teamBase + "/X", memberKey, value("member-x"), 403, forbidden},
		refusal{"a Member deleting a team secret", http.MethodDelete, teamBase + "/X", memberKey, nil, 403, forbidden},
		refusal{"a Member listing the team secrets", http.MethodGet, teamBase, memberKey, nil, 403, forbidden},
		refusal{"a Member's bad name on a team secret", http.MethodPut, teamBase + "/gh_token", memberKey, value("v"), 403, forbidden},
	)
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			before := s.StoredSecrets(t)
			r := s.DoRaw(t, tc.method, tc.path, tc.key, tc.body)
			if r.Status != tc.status || r.ErrorMessage() != tc.message {
				t.Fatalf("got %d %q, want %d %q", r.Status, r.ErrorMessage(), tc.status, tc.message)
			}
			if after := s.StoredSecrets(t); after != before {
				t.Fatalf("the refused call changed the secrets:\nbefore %s\nafter %s", before, after)
			}
		})
	}

	for _, end := range ends {
		t.Run(end.name+" chunked body over the size limit", func(t *testing.T) {
			before := s.StoredSecrets(t)
			r := s.DoChunked(t, http.MethodPut, end.base+"/HUGE", end.key, value(strings.Repeat("v", 1<<20)))
			if r.Status != http.StatusRequestEntityTooLarge || r.ErrorMessage() != tooLarge {
				t.Fatalf("got %d %q, want 413 %q", r.Status, r.ErrorMessage(), tooLarge)
			}
			if after := s.StoredSecrets(t); after != before {
				t.Fatalf("the refused call changed the secrets:\nbefore %s\nafter %s", before, after)
			}
		})

		for _, tc := range []struct{ name, secret, value string }{
			{"name of 64 characters", strings.Repeat("A", 64), "v"},
			{"name of one underscore", "_", "v"},
			{"value of 65536 bytes", "BIG", strings.Repeat("v", 65536)},
			{"value of 32768 é", "WIDE", strings.Repeat("é", 32768)},
		} {
			t.Run(end.name+" "+tc.name, func(t *testing.T) {
				s.SetSecret(t, end.key, end.base, tc.secret, tc.value)
				got, _ := list(t, s, end.key, end.base)
				if !slices.Contains(secretNames(got), tc.secret) {
					t.Fatalf("%s not listed after the PUT: %v", tc.secret, secretNames(got))
				}
			})
		}
	}
}

func TestDeleteSecret(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	_, memberKey := s.MakeMember(t, "ann")
	for _, tc := range []struct{ name, base, key string }{
		{"own", "/api/v1/me/secrets", memberKey},
		{"team", "/api/v1/team/secrets", adminKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.SetSecret(t, tc.key, tc.base, "GH_TOKEN", "gh-value")
			r := s.Do(t, http.MethodDelete, tc.base+"/GH_TOKEN", tc.key, nil)
			if r.Status != http.StatusNoContent || len(r.Body) != 0 {
				t.Fatalf("DELETE: got %d %q, want 204 with an empty body", r.Status, r.Body)
			}
			if got, _ := list(t, s, tc.key, tc.base); len(got) != 0 {
				t.Fatalf("still listed after the DELETE: %v", secretNames(got))
			}
			for _, name := range []string{"GH_TOKEN", "NEVER_SET"} {
				r := s.Do(t, http.MethodDelete, tc.base+"/"+name, tc.key, nil)
				if r.Status != http.StatusNotFound || r.ErrorMessage() != "secret not found" {
					t.Fatalf("DELETE %s: got %d %q, want 404 %q", name, r.Status, r.ErrorMessage(), "secret not found")
				}
			}
		})
	}

	// A member's personal secret and the team's secret of one name are apart:
	// deleting one leaves the other.
	s.SetSecret(t, memberKey, "/api/v1/me/secrets", "SHARED", "mine")
	s.SetSecret(t, adminKey, "/api/v1/team/secrets", "SHARED", "team")
	if r := s.Do(t, http.MethodDelete, "/api/v1/team/secrets/SHARED", adminKey, nil); r.Status != http.StatusNoContent {
		t.Fatalf("DELETE the team's SHARED: status %d: %s", r.Status, r.Body)
	}
	if got, _ := list(t, s, memberKey, "/api/v1/me/secrets"); !slices.Equal(secretNames(got), []string{"SHARED"}) {
		t.Fatalf("the member lists %v after the team's delete, want [SHARED]", secretNames(got))
	}
}

// registerWorkspace registers a plain Git workspace of the name, on a new
// repository served over HTTP, through the Admin's key, and returns its id.
func registerWorkspace(t *testing.T, s *servertest.Server, adminKey, name string) string {
	t.Helper()
	srv := gitrepo.ServeHTTP(t, "127.0.0.1:0", gitrepo.New(t))
	r := s.Do(t, http.MethodPost, "/api/v1/workspaces", adminKey, map[string]any{
		"name": name, "hub": "git", "repo": srv.RepoURL(), "default_branch": "main",
		"health_command": "true", "image": "registry.test/" + name + ":1",
	})
	if r.Status != http.StatusCreated {
		t.Fatalf("registering workspace %s: status %d: %s", name, r.Status, r.Body)
	}
	var w struct {
		ID string `json:"id"`
	}
	r.JSON(t, &w)
	return w.ID
}

// workspacesOf is the workspaces the team secret name lists, failing the
// test when it is not listed.
func workspacesOf(t *testing.T, s *servertest.Server, adminKey, name string) []string {
	t.Helper()
	got, _ := list(t, s, adminKey, teamSecrets)
	for _, sec := range got {
		if sec.Name == name {
			if sec.Workspaces == nil {
				t.Fatalf("%s lists no workspaces array", name)
			}
			return sec.Workspaces
		}
	}
	t.Fatalf("%s is not listed: %v", name, secretNames(got))
	return nil
}

func TestTeamSecret_UnknownWorkspace(t *testing.T) {
	s := servertest.New(t)
	_, adminKey := s.AdminKey(t)
	web := registerWorkspace(t, s, adminKey, "web")
	docs := registerWorkspace(t, s, adminKey, "docs")
	put := func(body map[string]any) *servertest.Response {
		return s.Do(t, http.MethodPut, teamSecrets+"/X", adminKey, body)
	}
	wantStored := func(t *testing.T, r *servertest.Response, workspaces []string) {
		t.Helper()
		if r.Status != http.StatusNoContent {
			t.Fatalf("PUT X: status %d: %s", r.Status, r.Body)
		}
		if got := workspacesOf(t, s, adminKey, "X"); !slices.Equal(got, workspaces) {
			t.Fatalf("X lists workspaces %v, want %v", got, workspaces)
		}
	}
	// scopes renders every stored workspaces list, which StoredSecrets
	// leaves out.
	scopes := func(t *testing.T) string {
		t.Helper()
		var out string
		if err := s.DB().SqlDB.QueryRow(`SELECT coalesce(group_concat(workspaces, '|'), '') FROM outpost_secrets`).Scan(&out); err != nil {
			t.Fatalf("reading the stored workspaces lists: %v", err)
		}
		return out
	}
	wantRefused := func(t *testing.T, body map[string]any, message string) {
		t.Helper()
		before := s.StoredSecrets(t)
		list := scopes(t)
		r := put(body)
		if r.Status != http.StatusBadRequest || r.ErrorMessage() != message {
			t.Fatalf("got %d %q, want 400 %q", r.Status, r.ErrorMessage(), message)
		}
		after := scopes(t)
		if now := s.StoredSecrets(t); now != before || after != list {
			t.Fatalf("the refused PUT changed the secrets:\nbefore %s %s\nafter %s %s", before, list, now, after)
		}
	}

	wantRefused(t, map[string]any{"value": "v", "workspaces": []string{"nope"}}, "unknown workspace nope")
	wantRefused(t, map[string]any{"value": "v", "workspaces": []string{web, "nope"}}, "unknown workspace nope")
	wantRefused(t, map[string]any{"value": "v", "workspaces": "web"}, "workspaces must be a list of workspace ids or names")
	if got, _ := list(t, s, adminKey, teamSecrets); len(got) != 0 {
		t.Fatalf("a refused PUT stored %v", secretNames(got))
	}

	wantStored(t, put(map[string]any{"value": "v1", "workspaces": []string{web}}), []string{web})
	wantStored(t, put(map[string]any{"value": "v2"}), []string{web})
	wantRefused(t, map[string]any{"value": "v3", "workspaces": []string{"nope"}}, "unknown workspace nope")
	wantStored(t, put(map[string]any{"value": "v4", "workspaces": []string{"docs", web}}), []string{docs, web})
	wantStored(t, put(map[string]any{"value": "v5", "workspaces": []string{}}), []string{})

	values, err := secrets.ForSession(context.Background(), s.DB().SqlDB, s.Vault(), "someone", "")
	if err != nil {
		t.Fatalf("ForSession: %v", err)
	}
	if values["X"] != "v5" {
		t.Fatalf("a session in no workspace gets X %q, want v5 once its list is cleared", values["X"])
	}
}

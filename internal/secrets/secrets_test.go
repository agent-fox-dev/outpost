package secrets_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/secrets"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

var millisUTC = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$`)

// secret is a secret as the API lists it.
type secret struct {
	Name      string `json:"name"`
	UpdatedAt string `json:"updated_at"`
}

// put sets the secret at base/name to the value through the credential and
// returns the answer.
func put(t *testing.T, s *servertest.Server, credential, base, name, value string) *servertest.Response {
	t.Helper()
	return s.Do(t, http.MethodPut, base+"/"+name, credential, map[string]any{"value": value})
}

// mustPut sets a secret and fails the test unless it answers 204 with an
// empty body.
func mustPut(t *testing.T, s *servertest.Server, credential, base, name, value string) {
	t.Helper()
	if r := put(t, s, credential, base, name, value); r.Status != http.StatusNoContent || len(r.Body) != 0 {
		t.Fatalf("PUT %s/%s: got %d %q, want 204 with an empty body", base, name, r.Status, r.Body)
	}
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
		if want := []string{"name", "updated_at"}; !slices.Equal(fields, want) {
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

// storedSecrets renders every stored secret row, its sealed value included,
// so that any change to the table shows.
func storedSecrets(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT id, scope, owner_id, name, hex(sealed), updated_at, COALESCE(updated_by, '')
		FROM outpost_secrets ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var f [7]string
		if err := rows.Scan(&f[0], &f[1], &f[2], &f[3], &f[4], &f[5], &f[6]); err != nil {
			t.Fatal(err)
		}
		b.WriteString(strings.Join(f[:], "|") + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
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

			mustPut(t, s, credential, tc.base, "ZETA", "z-value")
			mustPut(t, s, credential, tc.base, "ALPHA", "v1-value")
			first, _ := list(t, s, credential, tc.base)
			var t1 string
			for _, sec := range first {
				if sec.Name == "ALPHA" {
					t1 = sec.UpdatedAt
				}
			}
			if !millisUTC.MatchString(t1) {
				t.Fatalf("ALPHA's updated_at %q, want RFC 3339 UTC with milliseconds", t1)
			}
			time.Sleep(1100 * time.Millisecond)
			mustPut(t, s, credential, tc.base, "ALPHA", "v2-value")

			got, r := list(t, s, credential, tc.base)
			if want := []string{"ALPHA", "ZETA"}; !slices.Equal(secretNames(got), want) {
				t.Fatalf("listed %v, want %v (by name, ALPHA once)", secretNames(got), want)
			}
			if !millisUTC.MatchString(got[0].UpdatedAt) || got[0].UpdatedAt <= t1 {
				t.Fatalf("ALPHA's updated_at %q after the second PUT, want later than %q", got[0].UpdatedAt, t1)
			}
			for _, value := range []string{"z-value", "v1-value", "v2-value"} {
				if strings.Contains(string(r.Body), value) {
					t.Fatalf("the list holds the value %q: %s", value, r.Body)
				}
			}

			values, err := secrets.ForSession(context.Background(), s.DB().SqlDB, s.Vault(), reader)
			if err != nil {
				t.Fatalf("ForSession: %v", err)
			}
			if values["ALPHA"] != "v2-value" || values["ZETA"] != "z-value" {
				t.Fatalf("ForSession gives ALPHA %q and ZETA %q, want v2-value and z-value", values["ALPHA"], values["ZETA"])
			}
		})
	}
}

func TestSetSecret_RejectsBadInput(t *testing.T) {
	s := servertest.New(t)
	db := s.DB().SqlDB
	_, adminKey := s.AdminKey(t)
	_, memberKey := s.MakeMember(t, "ann")
	const (
		me        = "/api/v1/me/secrets"
		teamBase  = "/api/v1/team/secrets"
		badName   = "name must match ^[A-Z_][A-Z0-9_]{0,63}$"
		badValue  = "value must be 1 to 65536 bytes"
		badBody   = "body must be a JSON object"
		forbidden = "forbidden"
	)
	// A team secret the Member's refused DELETE would otherwise remove.
	mustPut(t, s, adminKey, teamBase, "X", "team-x")

	value := func(v any) []byte {
		b, err := json.Marshal(map[string]any{"value": v})
		if err != nil {
			t.Fatal(err)
		}
		return b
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
	for _, end := range []struct{ name, base, key string }{
		{"own", me, memberKey},
		{"team", teamBase, adminKey},
	} {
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
			before := storedSecrets(t, db)
			r := s.DoRaw(t, tc.method, tc.path, tc.key, tc.body)
			if r.Status != tc.status || r.ErrorMessage() != tc.message {
				t.Fatalf("got %d %q, want %d %q", r.Status, r.ErrorMessage(), tc.status, tc.message)
			}
			if after := storedSecrets(t, db); after != before {
				t.Fatalf("the refused call changed the secrets:\nbefore %s\nafter %s", before, after)
			}
		})
	}

	for _, end := range []struct{ name, base, key string }{
		{"own", me, memberKey},
		{"team", teamBase, adminKey},
	} {
		for _, tc := range []struct{ name, secret, value string }{
			{"name of 64 characters", strings.Repeat("A", 64), "v"},
			{"name of one underscore", "_", "v"},
			{"value of 65536 bytes", "BIG", strings.Repeat("v", 65536)},
			{"value of 32768 é", "WIDE", strings.Repeat("é", 32768)},
		} {
			t.Run(end.name+" "+tc.name, func(t *testing.T) {
				mustPut(t, s, end.key, end.base, tc.secret, tc.value)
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
			mustPut(t, s, tc.key, tc.base, "GH_TOKEN", "gh-value")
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
	mustPut(t, s, memberKey, "/api/v1/me/secrets", "SHARED", "mine")
	mustPut(t, s, adminKey, "/api/v1/team/secrets", "SHARED", "team")
	if r := s.Do(t, http.MethodDelete, "/api/v1/team/secrets/SHARED", adminKey, nil); r.Status != http.StatusNoContent {
		t.Fatalf("DELETE the team's SHARED: status %d: %s", r.Status, r.Body)
	}
	if got, _ := list(t, s, memberKey, "/api/v1/me/secrets"); !slices.Equal(secretNames(got), []string{"SHARED"}) {
		t.Fatalf("the member lists %v after the team's delete, want [SHARED]", secretNames(got))
	}
}

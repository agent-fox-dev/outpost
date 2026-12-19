package secrets_test

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/txsvc/apikit"
	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/servertest"
)

// openWithKey opens a sealed value the way the format is defined: the first
// 12 bytes are the nonce, the rest the AES-256-GCM ciphertext under key.
func openWithKey(key, sealed []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(sealed) < 12 {
		return nil, fmt.Errorf("sealed value of %d bytes is shorter than a nonce", len(sealed))
	}
	return gcm.Open(nil, sealed[:12], sealed[12:], nil)
}

// storedRow is one row of a table, every column read as bytes.
type storedRow struct {
	table   string
	columns map[string][]byte
}

func readRows(rt *rapid.T, db *sql.DB, table string) []storedRow {
	rows, err := db.Query(`SELECT * FROM ` + table)
	if err != nil {
		rt.Fatal(err)
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		rt.Fatal(err)
	}
	var out []storedRow
	for rows.Next() {
		values := make([][]byte, len(names))
		dest := make([]any, len(names))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			rt.Fatal(err)
		}
		r := storedRow{table: table, columns: map[string][]byte{}}
		for i, name := range names {
			r.columns[name] = values[i]
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		rt.Fatal(err)
	}
	return out
}

// atRest is a server with a member and an Admin who store values, and the
// key that seals them.
type atRest struct {
	s                   *servertest.Server
	adminKey, memberKey string
	key                 []byte
}

// stored are the values one run sent, by the row each must be sealed in,
// and the answers it got.
type stored struct {
	want    map[string]string
	answers []*servertest.Response
}

// store sends an account credential, a team key, a personal secret and a
// team secret, failing the run unless each is stored.
func (a atRest) store(rt *rapid.T, t *testing.T, account, teamKey, own, teamSecret string) stored {
	var out stored
	write := func(method, path, credential string, body map[string]any, status int) *servertest.Response {
		r := a.s.Do(t, method, path, credential, body)
		if r.Status != status {
			rt.Fatalf("%s %s: status %d, want %d: %s", method, path, r.Status, status, r.Body)
		}
		out.answers = append(out.answers, r)
		return r
	}
	var ids struct {
		ID string `json:"id"`
	}
	write(http.MethodPost, "/api/v1/me/accounts", a.memberKey,
		map[string]any{"agent": "codex", "kind": "api_key", "name": "at rest", "credential": account}, http.StatusCreated).JSON(t, &ids)
	accountID := ids.ID
	write(http.MethodPost, "/api/v1/team/keys", a.adminKey,
		map[string]any{"agent": "claude-code", "name": "at rest", "credential": teamKey}, http.StatusCreated).JSON(t, &ids)
	teamKeyID := ids.ID
	write(http.MethodPut, "/api/v1/me/secrets/AT_REST", a.memberKey, map[string]any{"value": own}, http.StatusNoContent)
	write(http.MethodPut, "/api/v1/team/secrets/AT_REST", a.adminKey, map[string]any{"value": teamSecret}, http.StatusNoContent)
	out.want = map[string]string{
		"account " + accountID:  account,
		"account " + teamKeyID:  teamKey,
		"secret member AT_REST": own,
		"secret team AT_REST":   teamSecret,
	}
	return out
}

// checkSealedRows fails the run unless every account and secret row is one
// of want's, holds no value as it was sent in any column, and its sealed
// column opens under the key to its value.
func (a atRest) checkSealedRows(rt *rapid.T, want map[string]string, saved []string) {
	db := a.s.DB().SqlDB
	seen := map[string]bool{}
	rows := append(readRows(rt, db, "outpost_agent_accounts"), readRows(rt, db, "outpost_secrets")...)
	for _, r := range rows {
		for column, b := range r.columns {
			for _, v := range saved {
				if bytes.Contains(b, []byte(v)) {
					rt.Fatalf("%s.%s holds the value %q as it was sent", r.table, column, v)
				}
			}
		}
		var which string
		if r.table == "outpost_agent_accounts" {
			which = "account " + string(r.columns["id"])
		} else {
			which = "secret " + string(r.columns["scope"]) + " " + string(r.columns["name"])
		}
		expected, ok := want[which]
		if !ok {
			rt.Fatalf("an unexpected row %s", which)
		}
		opened, err := openWithKey(a.key, r.columns["sealed"])
		if err != nil {
			rt.Fatalf("%s: the sealed column does not open under secret.key: %v", which, err)
		}
		if string(opened) != expected {
			rt.Fatalf("%s: the sealed column opens to %q, want %q", which, opened, expected)
		}
		seen[which] = true
	}
	if len(seen) != len(want) {
		rt.Fatalf("stored rows %v, want one for each of %v", seen, want)
	}
}

func TestValues_NeverStoredPlainOrReturned(t *testing.T) {
	s := servertest.New(t)
	db := s.DB().SqlDB
	a := atRest{s: s}
	_, a.adminKey = s.AdminKey(t)
	_, a.memberKey = s.MakeMember(t, "ann")
	key, err := os.ReadFile(filepath.Join(apikit.ConfigDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	a.key = key
	alnum := []rune("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789")
	values := rapid.StringOfN(rapid.SampledFrom(alnum), 8, 512, -1)

	callers := []struct{ name, credential string }{
		{"the owner", a.memberKey},
		{"an Admin", a.adminKey},
		{"the admin token", s.AdminToken},
	}
	gets := []string{
		"/api/v1/me/accounts",
		"/api/v1/me/secrets",
		"/api/v1/me/session-preview?agent=codex",
		"/api/v1/me/session-preview?agent=claude-code",
		"/api/v1/team/keys",
		"/api/v1/team/secrets",
		"/api/v1/team/audit",
	}

	rapid.Check(t, func(rt *rapid.T) {
		for _, table := range []string{"outpost_agent_accounts", "outpost_secrets"} {
			if _, err := db.Exec(`DELETE FROM ` + table); err != nil {
				rt.Fatal(err)
			}
		}
		account := values.Draw(rt, "account credential")
		teamKey := values.Draw(rt, "team key credential")
		own := values.Draw(rt, "personal secret value")
		teamSecret := values.Draw(rt, "team secret value")
		saved := []string{account, teamKey, own, teamSecret}

		run := a.store(rt, t, account, teamKey, own, teamSecret)
		for _, c := range callers {
			for _, path := range gets {
				run.answers = append(run.answers, s.Do(t, http.MethodGet, path, c.credential, nil))
			}
		}
		for _, r := range run.answers {
			for _, v := range saved {
				if bytes.Contains(r.Body, []byte(v)) {
					rt.Fatalf("an answer (status %d) holds the value %q: %s", r.Status, v, r.Body)
				}
			}
		}
		a.checkSealedRows(rt, run.want, saved)
	})
}

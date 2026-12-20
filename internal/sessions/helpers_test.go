package sessions_test

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/servertest"
	"github.com/agent-fox-dev/outpost/internal/tasks"
)

// apikitTime is how apikit writes times.
const apikitTime = "2006-01-02T15:04:05Z"

// homeOf is the agent's home directory of task n, in its volume.
func homeOf(t testing.TB, s *servertest.Sessions, n int64) string {
	t.Helper()
	dir := s.Local.VolumeDir(tasks.ContainerName(n))
	if dir == "" {
		t.Fatalf("task %d has no volume", n)
	}
	return filepath.Join(dir, "home")
}

// tokenOf reads task n's token file, failing unless its mode is 0600.
func tokenOf(t testing.TB, s *servertest.Sessions, n int64) string {
	t.Helper()
	path := filepath.Join(homeOf(t, s, n), ".outpost", "token")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("task %d's token file: %v", n, err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("task %d's token file has mode %v, want 0600", n, fi.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// tokenID is the token's id: ak_pat_<id>_<secret>.
func tokenID(tok string) string {
	if len(tok) < len("ak_pat_")+8 {
		return ""
	}
	return tok[len("ak_pat_") : len("ak_pat_")+8]
}

// status is the status of GET path with the credential.
func status(t testing.TB, s *servertest.Server, credential, path string) int {
	t.Helper()
	return s.Do(t, http.MethodGet, path, credential, nil).Status
}

// revokedAt reads the pats row's revoked_at of the token.
func revokedAt(t testing.TB, s *servertest.Server, tok string) sql.NullString {
	t.Helper()
	var at sql.NullString
	if err := s.DB().SqlDB.QueryRow(`SELECT revoked_at FROM pats WHERE token_id = ?`, tokenID(tok)).Scan(&at); err != nil {
		t.Fatalf("reading the token's pats row: %v", err)
	}
	return at
}

// expireAt sets the expiry of the token in pats and outpost_session_tokens.
func expireAt(t testing.TB, s *servertest.Server, tok string, at time.Time) {
	t.Helper()
	v := at.UTC().Format(apikitTime)
	for _, q := range []string{
		`UPDATE pats SET expires_at = ? WHERE token_id = ?`,
		`UPDATE outpost_session_tokens SET expires_at = ? WHERE token_id = ?`,
	} {
		if _, err := s.DB().SqlDB.Exec(q, v, tokenID(tok)); err != nil {
			t.Fatal(err)
		}
	}
}

// waitFor polls cond every 20 ms until it holds, failing after the
// timeout.
func waitFor(t testing.TB, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("after %v: %s", timeout, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

var ctx = context.Background()

// Package sessions gives each task's session a token of its own: a
// personal access token of the task's owner with the scopes team:read,
// tasks:read and tasks:drive, limited to the task's routes, written to
// the agent's home, renewed while the session runs and revoked when it
// ends.
package sessions

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/agent-fox-dev/outpost/internal/engine"
)

// Permissions are a session token's scopes.
var Permissions = []string{"team:read", "tasks:read", "tasks:drive"}

// Lifetime is how long a session token is valid.
const Lifetime = 24 * time.Hour

// TimeLayout is how apikit writes times, and how the session tokens' times
// are written.
const TimeLayout = "2006-01-02T15:04:05Z"

// Paths in the task's container: the agent's home holds .outpost/token and
// .outpost/headers.sh.
const (
	Home          = "/outpost/home"
	TokenPath     = Home + "/.outpost/token"
	HeadersHelper = Home + "/.outpost/headers.sh"
)

// HeadersScript prints the Authorization header of the token in
// $HOME/.outpost/token, read each time it runs, so a renewed token is
// used at once.
const HeadersScript = `#!/bin/sh
printf '{"Authorization": "Bearer %s"}\n' "$(cat "$HOME/.outpost/token")"
`

// alphabet is the characters of a token's id and secret, as apikit draws
// them.
const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// locks serialize the token changes of each task: an issue, a renewal or
// a revocation.
var (
	locksMu sync.Mutex
	locks   = map[int64]*sync.Mutex{}
)

func lock(n int64) func() {
	locksMu.Lock()
	l, ok := locks[n]
	if !ok {
		l = &sync.Mutex{}
		locks[n] = l
	}
	locksMu.Unlock()
	l.Lock()
	return l.Unlock
}

// Issue issues a session token of task n, owned by ownerID: a pats row in
// apikit's format named "session task <n>", valid for Lifetime, and its
// outpost_session_tokens row. It answers the token, ak_pat_<id>_<secret>.
func Issue(ctx context.Context, db *sql.DB, ownerID string, n int64, now time.Time) (string, error) {
	defer lock(n)()
	return issue(ctx, db, ownerID, n, now)
}

func issue(ctx context.Context, db *sql.DB, ownerID string, n int64, now time.Time) (string, error) {
	id, err := random(8)
	if err != nil {
		return "", err
	}
	secret, err := random(32)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(secret))
	perms, _ := json.Marshal(Permissions)
	issued := now.UTC().Format(TimeLayout)
	expires := now.Add(Lifetime).UTC().Format(TimeLayout)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO pats (token_id, user_id, name, secret_hash, permissions, expires_days, expires_at, created_at)
		 VALUES (?, ?, ?, ?, ?, 1, ?, ?)`,
		id, ownerID, fmt.Sprintf("session task %d", n), hex.EncodeToString(sum[:]), string(perms), expires, issued); err != nil {
		return "", fmt.Errorf("storing the session token: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO outpost_session_tokens (token_id, task_number, issued_at, expires_at) VALUES (?, ?, ?, ?)`,
		id, n, issued, expires); err != nil {
		return "", fmt.Errorf("recording the session token: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return "ak_pat_" + id + "_" + secret, nil
}

// random draws n characters of alphabet with crypto/rand, without bias.
func random(n int) (string, error) {
	const unbiased = 252 // the largest multiple of 36 below 256
	out := make([]byte, 0, n)
	buf := make([]byte, 1)
	for len(out) < n {
		if _, err := io.ReadFull(rand.Reader, buf); err != nil {
			return "", err
		}
		if buf[0] < unbiased {
			out = append(out, alphabet[int(buf[0])%len(alphabet)])
		}
	}
	return string(out), nil
}

// RevokeSession revokes every token of task n's session not yet revoked,
// renewed ones included: their pats rows and their outpost_session_tokens
// rows get revoked_at.
func RevokeSession(ctx context.Context, db *sql.DB, n int64, now time.Time) error {
	defer lock(n)()
	at := now.UTC().Format(TimeLayout)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`UPDATE pats SET revoked_at = ? WHERE revoked_at IS NULL AND token_id IN
		 (SELECT token_id FROM outpost_session_tokens WHERE task_number = ? AND revoked_at IS NULL)`, at, n); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE outpost_session_tokens SET revoked_at = ? WHERE task_number = ? AND revoked_at IS NULL`, at, n); err != nil {
		return err
	}
	return tx.Commit()
}

// revokeToken revokes the one session token tok.
func revokeToken(ctx context.Context, db *sql.DB, tok string, now time.Time) error {
	id := strings.SplitN(strings.TrimPrefix(tok, "ak_pat_"), "_", 2)[0]
	at := now.UTC().Format(TimeLayout)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE pats SET revoked_at = ? WHERE token_id = ? AND revoked_at IS NULL`, at, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE outpost_session_tokens SET revoked_at = ? WHERE token_id = ? AND revoked_at IS NULL`, at, id); err != nil {
		return err
	}
	return tx.Commit()
}

// writeFile is the exec that writes its standard input to the file of the
// agent's home atomically, with mode 0600 (umask 077) or, with chmod set,
// that mode after.
func writeFile(name, chmod string) string {
	script := `umask 077 && mkdir -p "$HOME/.outpost" && cat > "$HOME/.outpost/` + name + `.new"`
	if chmod != "" {
		script += ` && chmod ` + chmod + ` "$HOME/.outpost/` + name + `.new"`
	}
	return script + ` && mv "$HOME/.outpost/` + name + `.new" "$HOME/.outpost/` + name + `"`
}

// Install writes the token to the agent's home in the container, and the
// headers helper beside it, as the agent's user.
func Install(ctx context.Context, eng engine.Engine, containerID, token string) error {
	if err := put(ctx, eng, containerID, writeFile("token", ""), token); err != nil {
		return fmt.Errorf("writing the session token: %w", err)
	}
	if err := put(ctx, eng, containerID, writeFile("headers.sh", "700"), HeadersScript); err != nil {
		return fmt.Errorf("writing the headers helper: %w", err)
	}
	return nil
}

// WriteToken writes the token file alone.
func WriteToken(ctx context.Context, eng engine.Engine, containerID, token string) error {
	if err := put(ctx, eng, containerID, writeFile("token", ""), token); err != nil {
		return fmt.Errorf("writing the session token: %w", err)
	}
	return nil
}

// put runs the script as the agent's user with the input on its standard
// input, failing unless it exits 0.
func put(ctx context.Context, eng engine.Engine, containerID, script, input string) error {
	proc, err := eng.Exec(ctx, containerID, engine.ExecSpec{
		Cmd: []string{"sh", "-c", script}, Env: map[string]string{"HOME": Home}, User: "1000:1000", MergeStderr: true,
	})
	if err != nil {
		return err
	}
	go func() {
		_, _ = io.WriteString(proc.Stdin(), input)
		_ = proc.Stdin().Close()
	}()
	out, _ := io.ReadAll(proc.Stdout())
	code, err := proc.Wait()
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("exit code %d: %s", code, strings.TrimSpace(string(out)))
	}
	return nil
}

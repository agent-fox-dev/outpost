// Package team holds the team: its organization, members, roles and invites.
package team

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/txsvc/apikit"
)

// EnsureTeam returns the id of the team's organization. On a database with
// no team recorded it creates the organization with the given name and
// records it, in one transaction; on every later call it returns the
// recorded team and ignores the name.
func EnsureTeam(ctx context.Context, db *apikit.DB, name string) (string, error) {
	var orgID string
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT org_id FROM outpost_team WHERE id = 1`).Scan(&orgID)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		orgID = uuid.NewString()
		now := apikit.NowUTC()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO orgs (id, name, slug, url, owner_id, status, created_at, updated_at)
			 VALUES (?, ?, ?, NULL, NULL, 'active', ?, ?)`,
			orgID, name, Slug(name), now, now,
		); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO outpost_team (id, org_id) VALUES (1, ?)`, orgID)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("creating the team: %w", err)
	}
	return orgID, nil
}

// Slug derives an organization slug from a team name: lowercased, every run
// of characters outside a-z and 0-9 turned into one '-', trimmed of '-', and
// "team" when nothing is left.
func Slug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "team"
	}
	return slug
}

package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// AddColumn adds the column to the table with its declaration, unless the
// table already has it, so that a database created before the column
// existed gains it at the next start. It reads PRAGMA table_info first; a
// table that does not exist is an error.
func AddColumn(ctx context.Context, db *sql.DB, table, column, decl string) error {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return fmt.Errorf("reading the columns of %s: %w", table, err)
	}
	defer rows.Close()
	var found, has bool
	for rows.Next() {
		found = true
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("reading the columns of %s: %w", table, err)
		}
		if name == column {
			has = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading the columns of %s: %w", table, err)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("adding the column %s: no table %s", column, table)
	}
	if has {
		return nil
	}
	if _, err := db.ExecContext(ctx,
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, quote(table), quote(column), decl)); err != nil {
		return fmt.Errorf("adding the column %s to %s: %w", column, table, err)
	}
	return nil
}

// quote quotes a table or column name as an SQLite identifier.
func quote(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

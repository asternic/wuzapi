package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const uniqueUserTokensSQL = `CREATE UNIQUE INDEX IF NOT EXISTS idx_users_token ON users(token)`

// Credentials must remain unique across processes as well as concurrent HTTP
// handlers. Identify only this constraint so unrelated database failures stay 500.
func isUserTokenConflict(err error) bool {
	var pgErr *pq.Error
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505" && pgErr.Constraint == "idx_users_token"
	}
	var sqliteErr *sqlite.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE &&
		strings.Contains(sqliteErr.Error(), "UNIQUE constraint failed: users.token")
}

// Never choose an owner or silently rotate existing credentials. Fail the
// migration transaction with actionable account IDs, without exposing tokens.
func migrateUniqueUserTokens(tx *sqlx.Tx) error {
	var ids []string
	if err := tx.Select(&ids, `SELECT id FROM users WHERE token IN (
  SELECT token FROM users GROUP BY token HAVING COUNT(*) > 1
 ) ORDER BY id LIMIT 21`); err != nil {
		return err
	}
	if len(ids) > 0 {
		more := ""
		if len(ids) > 20 {
			ids = ids[:20]
			more = ", ..."
		}
		return fmt.Errorf("duplicate user tokens detected for user IDs [%s%s]; assign distinct tokens to these accounts before retrying migration; credentials have not been changed", strings.Join(ids, ", "), more)
	}
	_, err := tx.Exec(uniqueUserTokensSQL)
	return err
}

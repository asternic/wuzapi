package main

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const maxUserTokenBytes = 1024
const invalidTokenMessage = "token must be valid UTF-8 without NUL and at most 1024 bytes"

func validTokenFormat(token string) bool {
	return len(token) <= maxUserTokenBytes && utf8.ValidString(token) && !strings.ContainsRune(token, '\x00')
}

// Only grandfather exceptional credentials present at startup. A match permits
// normal authentication, never grants access or bypasses rotation/deletion.
func (s *server) loadLegacyTokens() error {
	query := `SELECT token FROM users WHERE octet_length(token) > $1`
	if s.db.DriverName() == "sqlite" {
		query = `SELECT token FROM users WHERE length(CAST(token AS BLOB)) > $1 OR instr(token, char(0)) > 0`
	}
	var tokens []string
	if err := s.db.Select(&tokens, query, maxUserTokenBytes); err != nil {
		return err
	}
	s.legacyTokens = make(map[string]struct{}, len(tokens))
	for _, token := range tokens {
		s.legacyTokens[token] = struct{}{}
	}
	return nil
}

func (s *server) acceptsUserToken(token string) bool {
	if !validTokenFormat(token) {
		if _, ok := s.legacyTokens[token]; !ok {
			return false
		}
	}
	return strings.TrimSpace(token) != ""
}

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

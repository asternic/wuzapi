package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jmoiron/sqlx"
)

func TestSQLiteReadOnlyURI(t *testing.T) {
	tests := []struct {
		name string
		path string
		want string
	}{
		{
			name: "unix path",
			path: "/var/lib/wuzapi/users.db",
			want: "file:///var/lib/wuzapi/users.db?mode=ro",
		},
		{
			name: "unix path with spaces and hash",
			path: "/tmp/my dir/users#1.db",
			want: "file:///tmp/my%20dir/users%231.db?mode=ro",
		},
		{
			name: "windows drive path",
			path: "C:/Users/test/users.db",
			want: "file:///C:/Users/test/users.db?mode=ro",
		},
		{
			name: "windows drive path with spaces",
			path: "C:/Users/my dir/users#1.db",
			want: "file:///C:/Users/my%20dir/users%231.db?mode=ro",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sqliteReadOnlyURI(tc.path); got != tc.want {
				t.Fatalf("sqliteReadOnlyURI(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
}

func TestMigrateSQLiteUsersMigratesTablesIndexesAndSequences(t *testing.T) {
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "users.db")
	destPath := filepath.Join(dir, "main.db")

	srcDB, err := sqlx.Open("sqlite", sourcePath)
	if err != nil {
		t.Fatalf("open source db: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE users (id TEXT PRIMARY KEY, name TEXT NOT NULL, token TEXT NOT NULL)`,
		`CREATE INDEX idx_legacy_users_name ON users(name)`,
		`CREATE TABLE message_history (id INTEGER PRIMARY KEY AUTOINCREMENT, user_id TEXT NOT NULL, message_id TEXT NOT NULL)`,
		`INSERT INTO users (id, name, token) VALUES ('u1', 'Alice', 'tok-1'), ('u2', 'Bob', 'tok-2')`,
		`INSERT INTO message_history (user_id, message_id) VALUES ('u1', 'm1'), ('u1', 'm2')`,
	} {
		if _, err := srcDB.Exec(stmt); err != nil {
			srcDB.Close()
			t.Fatalf("seed source db (%s): %v", stmt, err)
		}
	}
	if err := srcDB.Close(); err != nil {
		t.Fatalf("close source db: %v", err)
	}

	// Destination already has a whatsmeow table, as on a real upgrade.
	dstSeed, err := sqlx.Open("sqlite", destPath)
	if err != nil {
		t.Fatalf("open dest seed db: %v", err)
	}
	if _, err := dstSeed.Exec(`CREATE TABLE whatsmeow_device (jid TEXT PRIMARY KEY); INSERT INTO whatsmeow_device (jid) VALUES ('5511000000000:1@s.whatsapp.net')`); err != nil {
		dstSeed.Close()
		t.Fatalf("seed dest db: %v", err)
	}
	if err := dstSeed.Close(); err != nil {
		t.Fatalf("close dest seed db: %v", err)
	}

	if err := migrateSQLiteUsers(destPath, sourcePath); err != nil {
		t.Fatalf("migrateSQLiteUsers failed: %v", err)
	}

	// Re-running must be an idempotent no-op.
	if err := migrateSQLiteUsers(destPath, sourcePath); err != nil {
		t.Fatalf("second migrateSQLiteUsers failed: %v", err)
	}

	dstDB, err := sqlx.Open("sqlite", destPath)
	if err != nil {
		t.Fatalf("reopen dest db: %v", err)
	}
	defer dstDB.Close()

	var userCount, msgCount, devCount, idxCount, seqVal int
	if err := dstDB.Get(&userCount, `SELECT COUNT(*) FROM users`); err != nil {
		t.Fatalf("count users: %v", err)
	}
	if userCount != 2 {
		t.Fatalf("got %d users, want 2", userCount)
	}
	if err := dstDB.Get(&msgCount, `SELECT COUNT(*) FROM message_history`); err != nil {
		t.Fatalf("count message_history: %v", err)
	}
	if msgCount != 2 {
		t.Fatalf("got %d messages, want 2", msgCount)
	}
	if err := dstDB.Get(&devCount, `SELECT COUNT(*) FROM whatsmeow_device`); err != nil {
		t.Fatalf("count whatsmeow_device: %v", err)
	}
	if devCount != 1 {
		t.Fatalf("got %d devices, want 1", devCount)
	}
	if err := dstDB.Get(&idxCount, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_legacy_users_name'`); err != nil {
		t.Fatalf("check index: %v", err)
	}
	if idxCount != 1 {
		t.Fatalf("expected migrated index idx_legacy_users_name")
	}
	if err := dstDB.Get(&seqVal, `SELECT seq FROM sqlite_sequence WHERE name='message_history'`); err != nil {
		t.Fatalf("check sqlite_sequence: %v", err)
	}
	if seqVal != 2 {
		t.Fatalf("got sqlite_sequence seq=%d, want 2", seqVal)
	}
}

func TestMigrateSQLiteUsersNoOpWhenSourceMissing(t *testing.T) {
	dir := t.TempDir()
	destPath := filepath.Join(dir, "main.db")
	sourcePath := filepath.Join(dir, "nonexistent_users.db")

	if err := migrateSQLiteUsers(destPath, sourcePath); err != nil {
		t.Fatalf("expected nil when source is missing, got: %v", err)
	}
	if _, err := os.Stat(destPath); !os.IsNotExist(err) {
		t.Fatalf("expected dest not to be created when source is missing, stat err=%v", err)
	}
}

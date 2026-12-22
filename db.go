package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/rs/zerolog/log"
	"go.mau.fi/whatsmeow/types"
	_ "modernc.org/sqlite"
)

type DatabaseConfig struct {
	Type     string
	Host     string
	Port     string
	User     string
	Password string
	Name     string
	Path     string
	SSLMode  string
}

func InitializeDatabase(exPath, dataDirFlag string) (*sqlx.DB, error) {
	config := getDatabaseConfig(exPath, dataDirFlag)

	if config.Type == "postgres" {
		return initializePostgres(config)
	}
	return initializeSQLite(config)
}

func getDatabaseConfig(exPath, dataDirFlag string) DatabaseConfig {
	dbUser := os.Getenv("DB_USER")
	dbPassword := os.Getenv("DB_PASSWORD")
	dbName := os.Getenv("DB_NAME")
	dbHost := os.Getenv("DB_HOST")
	dbPort := os.Getenv("DB_PORT")
	dbSSL := os.Getenv("DB_SSLMODE")

	sslMode := dbSSL
	if dbSSL == "true" {
		sslMode = "require"
	} else if dbSSL == "false" || dbSSL == "" {
		sslMode = "disable"
	}

	if dbUser != "" && dbPassword != "" && dbName != "" && dbHost != "" && dbPort != "" {
		return DatabaseConfig{
			Type:     "postgres",
			Host:     dbHost,
			Port:     dbPort,
			User:     dbUser,
			Password: dbPassword,
			Name:     dbName,
			SSLMode:  sslMode,
		}
	}

	// Use datadir flag if provided, otherwise fall back to executable directory
	dataPath := exPath
	if dataDirFlag != "" {
		dataPath = dataDirFlag
	}

	return DatabaseConfig{
		Type: "sqlite",
		Path: filepath.Join(dataPath, "dbdata"),
	}
}

func initializePostgres(config DatabaseConfig) (*sqlx.DB, error) {
	dsn := fmt.Sprintf(
		"user=%s password=%s dbname=%s host=%s port=%s sslmode=%s",
		config.User, config.Password, config.Name, config.Host, config.Port, config.SSLMode,
	)

	db, err := sqlx.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open postgres connection: %w", err)
	}

	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("failed to ping postgres database: %w", err)
	}

	var databaseName, schemaName string
	if err := db.QueryRow("SELECT current_database(), current_schema()").Scan(&databaseName, &schemaName); err != nil {
		return nil, fmt.Errorf("failed to identify postgres database: %w", err)
	}
	log.Info().
		Str("driver", "postgres").
		Str("host", config.Host).
		Str("port", config.Port).
		Str("database", databaseName).
		Str("schema", schemaName).
		Str("user", config.User).
		Str("sslmode", config.SSLMode).
		Msg("Database connection established")

	return db, nil
}

func initializeSQLite(config DatabaseConfig) (*sqlx.DB, error) {
	if err := os.MkdirAll(config.Path, 0751); err != nil {
		return nil, fmt.Errorf("could not create dbdata directory: %w", err)
	}

	dbPath := filepath.ToSlash(filepath.Join(config.Path, "main.db"))
	if err := migrateSQLiteUsers(dbPath, filepath.Join(config.Path, "users.db")); err != nil {
		return nil, fmt.Errorf("failed to migrate users.db: %w", err)
	}
	db, err := sqlx.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("failed to open sqlite database: %w", err)
	}

	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("failed to ping sqlite database: %w", err)
	}

	return db, nil
}

// HistoryMessage is one message_history row. Timestamp is when the row was
// stored; SentAt is the send time WhatsApp reported (nil when unknown, e.g.
// rows stored before the column existed).
type HistoryMessage struct {
	ID              int        `json:"id" db:"id"`
	UserID          string     `json:"user_id" db:"user_id"`
	ChatJID         string     `json:"chat_jid" db:"chat_jid"`
	SenderJID       string     `json:"sender_jid" db:"sender_jid"`
	MessageID       string     `json:"message_id" db:"message_id"`
	Timestamp       time.Time  `json:"timestamp" db:"timestamp"`
	SentAt          *time.Time `json:"sent_at,omitempty" db:"sent_at"`
	MessageType     string     `json:"message_type" db:"message_type"`
	TextContent     string     `json:"text_content" db:"text_content"`
	MediaLink       string     `json:"media_link" db:"media_link"`
	QuotedMessageID string     `json:"quoted_message_id,omitempty" db:"quoted_message_id"`
	DataJson        string     `json:"data_json" db:"datajson"`
}

// saveMessageToHistory stores one message. sentAt is the send time WhatsApp
// reported for it; pass the zero time when it is unknown and sent_at stays NULL.
func (s *server) saveMessageToHistory(userID, chatJID, senderJID, messageID, messageType, textContent, mediaLink, quotedMessageID, dataJson string, sentAt time.Time) error {
	// Serialize persistence with user deletion and read the current retention setting.
	// PostgreSQL takes FOR KEY SHARE on the user row: it blocks the deletion but not other saves,
	// so a large history sync doesn't queue every message of the user behind one lock.
	// SQLite acquires its write lock before reading.
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.db.DriverName() != "postgres" {
		if _, err = tx.Exec("UPDATE users SET history=history WHERE id=?", userID); err != nil {
			return err
		}
	}
	queryLimit := "SELECT COALESCE(history, 0) FROM users WHERE id=?"
	if s.db.DriverName() == "postgres" {
		queryLimit += " FOR KEY SHARE"
	}
	var limit int
	if err = tx.Get(&limit, tx.Rebind(queryLimit), userID); err == sql.ErrNoRows {
		return nil
	} else if err != nil {
		return err
	}
	if limit <= 0 {
		return nil
	}
	// Lock the chat before the upsert, even when this save will skip trimming.
	// ON CONFLICT DO UPDATE locks existing rows even if its WHERE rejects the
	// update. Taking that row lock before the chat lock can deadlock with a trim
	// holding the chat lock and trying to delete the same old message.
	if s.db.DriverName() == "postgres" {
		if _, err = tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", userID+" "+chatJID); err != nil {
			return fmt.Errorf("failed to lock chat for history save: %w", err)
		}
	}
	// Idempotent insert: HistorySync batches (and reconnects) routinely redeliver
	// messages already persisted via the live Message event. The (user_id, message_id)
	// unique constraint makes those duplicates an expected condition, not an error,
	// so skip them silently instead of failing the insert and logging at ERROR. See #292.
	// Only upgrade legacy unknown rows when a recognized edit is redelivered.
	// Preserve their timestamp and never overwrite an original message or another chat.
	// Rebind adapts the ? placeholders to the active driver ($1.. on Postgres,
	// ? on SQLite), so the query is defined once. The conditional upsert is valid
	// on both Postgres and modern SQLite.
	query := s.db.Rebind(`INSERT INTO message_history (user_id, chat_jid, sender_jid, message_id, timestamp, sent_at, message_type, text_content, media_link, quoted_message_id, datajson)
              VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
              ON CONFLICT (user_id, message_id) DO UPDATE SET
                  message_type = excluded.message_type,
                  text_content = excluded.text_content,
                  quoted_message_id = excluded.quoted_message_id,
                  datajson = excluded.datajson
              WHERE message_history.message_type = 'unknown'
                AND excluded.message_type = 'edit'
                AND message_history.chat_jid = excluded.chat_jid`)
	var sentAtValue interface{}
	if !sentAt.IsZero() {
		// Use a canonical zone for both drivers. In particular, SQLite's time
		// parser cannot round-trip every name used by time.FixedZone.
		sentAtValue = sentAt.UTC()
	}
	_, err = tx.Exec(query, userID, chatJID, senderJID, messageID, time.Now(), sentAtValue, messageType, textContent, mediaLink, quotedMessageID, dataJson)
	if err != nil {
		return fmt.Errorf("failed to save message to history: %w", err)
	}
	// Trimming walks the whole chat, even when nothing is over the limit, so on chats with
	// many messages it can run on only every Nth save (WUZAPI_HISTORY_TRIM_INTERVAL).
	if s.shouldTrimMessageHistory(userID, chatJID) {
		if err = s.trimMessageHistory(tx, userID, chatJID, limit); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *server) shouldTrimMessageHistory(userID, chatJID string) bool {
	if historyTrimInterval <= 1 {
		return true
	}
	s.historySavesMu.Lock()
	defer s.historySavesMu.Unlock()
	if s.historySaves == nil {
		s.historySaves = make(map[historyChatKey]uint64)
	}
	key := historyChatKey{userID: userID, chatJID: chatJID}
	count := s.historySaves[key] + 1
	if count >= historyTrimInterval {
		// Completed intervals do not need to retain a counter in memory.
		delete(s.historySaves, key)
		return true
	}
	s.historySaves[key] = count
	return false
}

// Whatsmeow stores non-device JIDs for both the chat and sender. Only a
// recorded mapping can establish that a phone JID and a LID are equivalent.
func sameSecretJID(tx *sqlx.Tx, history, stored string) (bool, error) {
	if history == stored {
		return true, nil
	}
	jid, err := types.ParseJID(history)
	if err != nil || jid.IsEmpty() {
		return false, nil
	}
	jid = jid.ToNonAD()
	if jid.String() == stored {
		return true, nil
	}
	other, err := types.ParseJID(stored)
	if err != nil || other.IsEmpty() {
		return false, nil
	}
	if jid.Server == types.HiddenUserServer {
		jid, other = other, jid
	}
	if jid.Server != types.DefaultUserServer || other.Server != types.HiddenUserServer {
		return false, nil
	}
	var mapped bool
	err = tx.Get(&mapped, tx.Rebind("SELECT EXISTS(SELECT 1 FROM whatsmeow_lid_map WHERE pn=? AND lid=?)"), jid.User, other.User)
	return mapped, err
}

func trimMessageSecrets(tx *sqlx.Tx, expired string, userID, chatJID string, limit int) error {
	// A message ID can occur in multiple chats or under multiple senders.
	// Fetch only candidate keys, never the secret contents. Close the result
	// set before issuing further statements on this transaction's connection.
	var candidates []struct {
		Device        string `db:"our_jid"`
		Chat          string `db:"chat_jid"`
		Sender        string `db:"sender_jid"`
		Message       string `db:"message_id"`
		HistorySender string `db:"history_sender"`
	}
	query := `
        SELECT s.our_jid, s.chat_jid, s.sender_jid, s.message_id, h.sender_jid AS history_sender
        FROM (SELECT user_id, sender_jid, message_id ` + expired + `) h
        JOIN users u ON u.id = h.user_id AND u.device_jid <> ''
        JOIN whatsmeow_message_secrets s ON s.our_jid = u.device_jid AND s.message_id = h.message_id`
	if err := tx.Select(&candidates, tx.Rebind(query), userID, chatJID, limit); err != nil {
		return err
	}
	for _, key := range candidates {
		match, err := sameSecretJID(tx, chatJID, key.Chat)
		if err != nil {
			return err
		}
		if !match {
			continue
		}
		sender := key.HistorySender
		if sender == "me" {
			sender = key.Device
		}
		match, err = sameSecretJID(tx, sender, key.Sender)
		if err != nil {
			return err
		}
		if !match {
			continue
		}
		if _, err = tx.Exec(tx.Rebind(`DELETE FROM whatsmeow_message_secrets
            WHERE our_jid = ? AND chat_jid = ? AND sender_jid = ? AND message_id = ?`),
			key.Device, key.Chat, key.Sender, key.Message); err != nil {
			return err
		}
	}
	return nil
}

func (s *server) trimMessageHistory(tx *sqlx.Tx, userID, chatJID string, limit int) error {
	// Both cleanup operations must select the same rows, including timestamp ties.
	expired := `FROM message_history
        WHERE user_id = ? AND chat_jid = ? ORDER BY timestamp DESC, id DESC`
	if s.db.DriverName() != "postgres" {
		expired += " LIMIT -1"
	}
	expired += " OFFSET ?"
	queryHistory := tx.Rebind("DELETE FROM message_history WHERE id IN (SELECT id " + expired + ")")

	if s.db.DriverName() != "postgres" {
		s.messageSecretsOnce.Do(func() {
			if err := tx.Get(&s.hasMessageSecrets, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'whatsmeow_message_secrets')`); err != nil {
				log.Warn().Err(err).Msg("Failed to check message secrets table")
			}
		})
	}
	if s.db.DriverName() == "postgres" || s.hasMessageSecrets {
		// PostgreSQL aborts the transaction after a statement error, so isolate
		// this optional cleanup from the history insert and retention trim.
		if _, err := tx.Exec("SAVEPOINT trim_message_secrets"); err != nil {
			log.Warn().Err(err).Msg("Failed to create message secrets savepoint")
		} else {
			if err := trimMessageSecrets(tx, expired, userID, chatJID, limit); err != nil {
				log.Warn().Err(err).Msg("Failed to trim message secrets")
				if _, rollbackErr := tx.Exec("ROLLBACK TO SAVEPOINT trim_message_secrets"); rollbackErr != nil {
					return fmt.Errorf("failed to roll back message secrets trim: %w", rollbackErr)
				}
			}
			if _, err := tx.Exec("RELEASE SAVEPOINT trim_message_secrets"); err != nil {
				return fmt.Errorf("failed to release message secrets savepoint: %w", err)
			}
		}
	}

	if _, err := tx.Exec(queryHistory, userID, chatJID, limit); err != nil {
		return fmt.Errorf("failed to trim message history: %w", err)
	}

	return nil
}

func (s *server) deleteUserAndHistory(userID string) error {
	return s.deleteUserRecords(userID, true)
}

// Delete the user first to serialize with history writers. A missing user
// must leave all related records intact, including any retained history.
func (s *server) deleteUserRecords(userID string, removeHistory bool) error {
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(tx.Rebind("DELETE FROM users WHERE id=?"), userID)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return sql.ErrNoRows
	}
	if removeHistory {
		if _, err = tx.Exec(tx.Rebind("DELETE FROM message_history WHERE user_id=?"), userID); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(tx.Rebind("DELETE FROM disappearing_chats WHERE user_id=?"), userID); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.historySavesMu.Lock()
	for key := range s.historySaves {
		if key.userID == userID {
			delete(s.historySaves, key)
		}
	}
	s.historySavesMu.Unlock()
	return nil
}

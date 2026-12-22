package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
)

func TestSQLiteHistoryTrimWithoutSecrets(t *testing.T) {
	for _, brokenSecrets := range []bool{false, true} {
		t.Run(fmt.Sprintf("broken_secrets_%t", brokenSecrets), func(t *testing.T) {
			db, err := sqlx.Open("sqlite", ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			for _, query := range []string{
				`CREATE TABLE users (id TEXT PRIMARY KEY, history INTEGER)`,
				`CREATE TABLE message_history (id INTEGER PRIMARY KEY, user_id TEXT, chat_jid TEXT, sender_jid TEXT, message_id TEXT, timestamp DATETIME, sent_at DATETIME, message_type TEXT, text_content TEXT, media_link TEXT, quoted_message_id TEXT, datajson TEXT, UNIQUE(user_id, message_id))`,
				`INSERT INTO users (id, history) VALUES ('user', 2)`,
			} {
				if _, err := db.Exec(query); err != nil {
					t.Fatal(err)
				}
			}
			if brokenSecrets {
				if _, err := db.Exec(`CREATE TABLE whatsmeow_message_secrets (other_column TEXT)`); err != nil {
					t.Fatal(err)
				}
			}
			s := &server{db: db}
			for i := 0; i < 3; i++ {
				if err := s.saveMessageToHistory("user", "chat", "sender", fmt.Sprint(i), "text", "hello", "", "", "{}", time.Now().Add(time.Duration(i)*time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			var count int
			if err := db.Get(&count, `SELECT COUNT(*) FROM message_history`); err != nil {
				t.Fatal(err)
			}
			if count != 2 {
				t.Fatalf("got %d history rows, want 2", count)
			}
		})
	}
}

func TestTrimMessageHistoryScopesMessageSecretsToUserDevice(t *testing.T) {
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		if db.DriverName() == "sqlite" {
			db.SetMaxOpenConns(1)
		}
		// Replace placeholder table from historyTestDB with the real whatsmeow schema.
		if _, err := db.Exec(`DROP TABLE IF EXISTS whatsmeow_message_secrets`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE whatsmeow_message_secrets (
			our_jid TEXT,
			chat_jid TEXT,
			sender_jid TEXT,
			message_id TEXT,
			key BYTEA NOT NULL,
			PRIMARY KEY (our_jid, chat_jid, sender_jid, message_id)
		)`); err != nil {
			t.Fatal(err)
		}
		if err := initializeSchema(db); err != nil {
			t.Fatal(err)
		}

		const (
			devA      = "5511000000001:1@s.whatsapp.net"
			devB      = "5511000000002:2@s.whatsapp.net"
			groupChat = "120363000000000000@g.us"
			sender    = "5511999999999@s.whatsapp.net"
		)

		insertUser := db.Rebind(`INSERT INTO users (id, name, token, history, device_jid) VALUES (?, ?, ?, ?, ?)`)
		if _, err := db.Exec(insertUser, "userA", "A", "tok-a", 1, devA); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(insertUser, "userB", "B", "tok-b", 10, devB); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(insertUser, "userNoDev", "NoDev", "tok-nodev", 1, ""); err != nil {
			t.Fatal(err)
		}

		insertSecret := db.Rebind(`INSERT INTO whatsmeow_message_secrets (our_jid, chat_jid, sender_jid, message_id, key) VALUES (?, ?, ?, ?, ?)`)
		for _, row := range []struct{ ourJID, msgID string }{
			{devA, "SHARED-POLL-1"},
			{devB, "SHARED-POLL-1"},
			{devA, "KEEP-POLL-2"},
			{devB, "NODEV-POLL-1"},
		} {
			if _, err := db.Exec(insertSecret, row.ourJID, groupChat, sender, row.msgID, []byte("secret-key")); err != nil {
				t.Fatal(err)
			}
		}

		s := &server{db: db}
		t0 := time.Unix(1700000000, 0).UTC()
		if err := s.saveMessageToHistory("userA", groupChat, sender, "SHARED-POLL-1", "poll", "poll1", "", "", "{}", t0); err != nil {
			t.Fatal(err)
		}
		if err := s.saveMessageToHistory("userA", groupChat, sender, "KEEP-POLL-2", "poll", "poll2", "", "", "{}", t0.Add(time.Second)); err != nil {
			t.Fatal(err)
		}

		secretExists := func(ourJID, msgID string) bool {
			t.Helper()
			var n int
			if err := db.Get(&n, db.Rebind(`SELECT COUNT(*) FROM whatsmeow_message_secrets WHERE our_jid = ? AND message_id = ?`), ourJID, msgID); err != nil {
				t.Fatal(err)
			}
			return n > 0
		}

		if secretExists(devA, "SHARED-POLL-1") {
			t.Fatal("expected trimmed message secret for userA to be deleted")
		}
		if !secretExists(devA, "KEEP-POLL-2") {
			t.Fatal("expected retained message secret for userA to remain")
		}
		if !secretExists(devB, "SHARED-POLL-1") {
			t.Fatal("userA history trim deleted userB's message secret for the same message_id")
		}

		// A user with an empty device_jid must never delete another tenant's secrets.
		if err := s.saveMessageToHistory("userNoDev", groupChat, sender, "NODEV-POLL-1", "poll", "p1", "", "", "{}", t0); err != nil {
			t.Fatal(err)
		}
		if err := s.saveMessageToHistory("userNoDev", groupChat, sender, "NODEV-POLL-2", "poll", "p2", "", "", "{}", t0.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if !secretExists(devB, "NODEV-POLL-1") {
			t.Fatal("trim for user with empty device_jid deleted another tenant's message secret")
		}
	})
}

func TestTrimMessageHistoryMatchesChatAndSender(t *testing.T) {
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		s := deviceTestServer(t, db)
		const (
			device = "15550000001:2@s.whatsapp.net"
			own    = "15550000001@s.whatsapp.net"
			peer   = "15550000002@s.whatsapp.net"
			group  = "12345@g.us"
			other  = "67890@g.us"
		)
		savedTestDevice(t, device)
		insertDeviceTestUser(t, s, "u", own, device)
		db.MustExec("UPDATE users SET history=1 WHERE id='u'")
		db.MustExec("INSERT INTO whatsmeow_lid_map (lid,pn) VALUES ('101','15550000001'),('102','15550000002')")
		for _, tc := range []struct{ name, chat, sender, secretChat, secretSender string }{
			{"group", group, peer, group, peer},
			{"device sender", group, "15550000002:4@s.whatsapp.net", group, peer},
			{"incoming alias", "102@lid", "102@lid", peer, peer},
			{"outgoing alias", peer, "me", "102@lid", "101@lid"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for _, pair := range [][2]string{{tc.secretChat, tc.secretSender}, {other, tc.secretSender}, {tc.secretChat, "999@lid"}} {
					db.MustExec(db.Rebind("INSERT INTO whatsmeow_message_secrets (our_jid,chat_jid,sender_jid,message_id,key) VALUES (?,?,?,?,?)"), device, pair[0], pair[1], tc.name, []byte("fixture"))
				}
				for _, id := range []string{tc.name, tc.name + "-new"} {
					if err := s.saveMessageToHistory("u", tc.chat, tc.sender, id, "poll", "poll", "", "", "{}", time.Now()); err != nil {
						t.Fatal(err)
					}
				}
				var remaining, matched int
				err := db.QueryRow(db.Rebind(`SELECT COUNT(*), COUNT(CASE WHEN chat_jid=? AND sender_jid=? THEN 1 END)
                    FROM whatsmeow_message_secrets WHERE our_jid=? AND message_id=?`), tc.secretChat, tc.secretSender, device, tc.name).Scan(&remaining, &matched)
				if err != nil {
					t.Fatal(err)
				}
				if remaining != 2 || matched != 0 {
					t.Fatalf("remaining secrets=%d, matching secrets=%d, want 2 unrelated and 0 matching", remaining, matched)
				}
			})
		}
	})
}

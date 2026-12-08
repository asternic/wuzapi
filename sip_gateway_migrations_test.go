package main

import (
	"fmt"
	"testing"

	"github.com/jmoiron/sqlx"
)

// Exercise upgrades from each previously published SIP migration prefix and
// from main, rather than just testing fresh databases.
func TestSIPMigrationUpgradeCompatibility(t *testing.T) {
	for count := 0; count <= 4; count++ {
		t.Run(fmt.Sprintf("legacy-prefix-%d", count), func(t *testing.T) {
			historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
				if err := createMigrationsTable(db); err != nil {
					t.Fatal(err)
				}
				for _, migration := range migrations {
					if migration.ID < 18 {
						if err := applyMigration(db, migration); err != nil {
							t.Fatal(err)
						}
					}
				}
				if _, err := db.Exec("INSERT INTO users(id,name,token) VALUES('sip-upgrade-user','SIP Upgrade','sip-upgrade-fixture-token')"); err != nil {
					t.Fatal(err)
				}
				sipCount := 0
				for _, migration := range migrations {
					if migration.ID < sipTargetMigrationID || sipCount >= count {
						continue
					}
					legacy := migration
					legacy.ID = 18 + sipCount
					// Reproduce the schema/history written by the old SIP binary;
					// today's ID 18 dispatches to the core token migration.
					if _, err := db.Exec(legacy.UpSQL); err != nil {
						t.Fatal(err)
					}
					if _, err := db.Exec("INSERT INTO migrations(id,name) VALUES($1,$2)", legacy.ID, legacy.Name); err != nil {
						t.Fatal(err)
					}
					sipCount++
				}
				// A main-only database already owns migration 18 for token uniqueness.
				if count == 0 {
					for _, migration := range migrations {
						if migration.ID == 18 {
							if err := applyMigration(db, migration); err != nil {
								t.Fatal(err)
							}
						}
					}
				}
				if count >= 1 {
					if _, err := db.Exec("UPDATE users SET sip_gateway_target='sip:upgrade@pbx.example:5060' WHERE id='sip-upgrade-user'"); err != nil {
						t.Fatal(err)
					}
				}
				if count >= 2 {
					if _, err := db.Exec("UPDATE users SET sip_gateway_max_calls=8 WHERE id='sip-upgrade-user'"); err != nil {
						t.Fatal(err)
					}
				}
				if count >= 3 {
					if _, err := db.Exec("UPDATE users SET sip_gateway_outbound=true WHERE id='sip-upgrade-user'"); err != nil {
						t.Fatal(err)
					}
				}
				if count >= 4 {
					if _, err := db.Exec("UPDATE users SET sip_gateway_auth_username='upgrade-user',sip_gateway_auth_password='encrypted-credential-fixture' WHERE id='sip-upgrade-user'"); err != nil {
						t.Fatal(err)
					}
				}
				if err := initializeSchema(db); err != nil {
					t.Fatal(err)
				}
				if err := initializeSchema(db); err != nil {
					t.Fatalf("repeat initialization: %v", err)
				}
				applied, err := getAppliedMigrations(db)
				if err != nil {
					t.Fatal(err)
				}
				if applied[18] != "unique_user_tokens" {
					t.Fatal("core migration 18 was not applied")
				}
				for _, migration := range migrations {
					if migration.ID >= sipTargetMigrationID && applied[migration.ID] != migration.Name {
						t.Fatalf("missing SIP migration %d", migration.ID)
					}
				}
				var target *string
				var limit int
				var outbound bool
				var username, password string
				if err := db.QueryRow("SELECT sip_gateway_target,sip_gateway_max_calls,sip_gateway_outbound,sip_gateway_auth_username,sip_gateway_auth_password FROM users WHERE id='sip-upgrade-user'").Scan(&target, &limit, &outbound, &username, &password); err != nil {
					t.Fatal(err)
				}
				if count >= 1 && (target == nil || *target != "sip:upgrade@pbx.example:5060") {
					t.Fatal("saved SIP target changed")
				}
				expectedLimit := 2
				if count >= 2 {
					expectedLimit = 8
				}
				if limit != expectedLimit || outbound != (count >= 3) {
					t.Fatal("SIP limits or outbound permission changed")
				}
				if count >= 4 && (username != "upgrade-user" || password != "encrypted-credential-fixture") {
					t.Fatal("saved SIP credentials changed")
				}
				_, err = db.Exec("INSERT INTO users(id,name,token) VALUES('duplicate-token','Duplicate','sip-upgrade-fixture-token')")
				if !isUserTokenConflict(err) {
					t.Fatal("SIP upgrade skipped core token uniqueness")
				}
			})
		})
	}
}

func TestSIPMigrationIDNormalizationIsAtomic(t *testing.T) {
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		if err := createMigrationsTable(db); err != nil {
			t.Fatal(err)
		}
		// Simulate an inconsistent destination occupied by a different migration.
		for _, entry := range []struct {
			id   int
			name string
		}{
			{18, "add_sip_gateway_target"}, {19, "add_sip_gateway_max_calls"}, {sipMaxCallsMigrationID, "unrelated-migration"},
		} {
			if _, err := db.Exec("INSERT INTO migrations(id,name) VALUES($1,$2)", entry.id, entry.name); err != nil {
				t.Fatal(err)
			}
		}
		if err := normalizeLegacySIPMigrationIDs(db); err == nil {
			t.Fatal("conflicting destination was silently overwritten")
		}
		applied, err := getAppliedMigrations(db)
		if err != nil {
			t.Fatal(err)
		}
		if applied[18] != "add_sip_gateway_target" || applied[19] != "add_sip_gateway_max_calls" || applied[sipTargetMigrationID] != "" || applied[sipMaxCallsMigrationID] != "unrelated-migration" {
			t.Fatal("failed normalization left partial changes")
		}
	})
}

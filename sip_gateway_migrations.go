package main

import "github.com/jmoiron/sqlx"

const (
	sipTargetMigrationID   = 1001
	sipMaxCallsMigrationID = 1002
	sipOutboundMigrationID = 1003
	sipAuthMigrationID     = 1004
)

// Older SIP builds recorded these migrations as 18-21, colliding with main's
// released migration 18. Match both ID and name: a main database's migration 18
// must never be moved. Only migration bookkeeping changes; existing SIP columns
// and values remain intact, and unapplied migrations are handled normally.
func normalizeLegacySIPMigrationIDs(db *sqlx.DB) error {
	tx, err := db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, migration := range []struct {
		oldID, newID int
		name         string
	}{
		{18, sipTargetMigrationID, "add_sip_gateway_target"},
		{19, sipMaxCallsMigrationID, "add_sip_gateway_max_calls"},
		{20, sipOutboundMigrationID, "add_sip_gateway_outbound"},
		{21, sipAuthMigrationID, "add_sip_gateway_auth"},
	} {
		if _, err := tx.Exec("UPDATE migrations SET id=$1 WHERE id=$2 AND name=$3", migration.newID, migration.oldID, migration.name); err != nil {
			return err
		}
	}
	return tx.Commit()
}

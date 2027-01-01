package catalog

import (
	"context"
	"database/sql"
	"fmt"
)

// migrateSnapshotNameEncodingV19 records the reversible path-name encoding used
// by a snapshot tree. Existing snapshots migrate with an empty value (raw
// names), so their browser, ZIP, download and restore behavior is unchanged.
func migrateSnapshotNameEncodingV19(ctx context.Context, tx *sql.Tx) error {
	var present bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('file_snapshots') WHERE name='name_encoding')").Scan(&present); err != nil {
		return err
	}
	if !present {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE file_snapshots ADD COLUMN name_encoding TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("v19 snapshot name encoding migration: %w", err)
		}
	}
	return nil
}

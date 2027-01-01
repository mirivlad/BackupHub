package catalog

import (
	"context"
	"database/sql"
	"fmt"
)

// migrateBackupProgressV20 keeps the throttled live snapshot of each backup
// attempt on its existing schedule_runs row. Existing attempts have no saved
// progress and remain readable with an empty value.
func migrateBackupProgressV20(ctx context.Context, tx *sql.Tx) error {
	var present bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('schedule_runs') WHERE name='progress_json')").Scan(&present); err != nil {
		return err
	}
	if !present {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE schedule_runs ADD COLUMN progress_json TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("v20 backup progress migration: %w", err)
		}
	}
	return nil
}

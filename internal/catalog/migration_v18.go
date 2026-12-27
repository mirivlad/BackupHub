package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

func columnExists(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=?)`, table, column).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

func addColumnIfMissing(ctx context.Context, tx *sql.Tx, table, column, definition string) error {
	exists, err := columnExists(ctx, tx, table, column)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	if _, err = tx.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN `+column+` `+definition); err != nil {
		return fmt.Errorf("v18 %s.%s migration: %w", table, column, err)
	}
	return nil
}

// v18 adds durable maintenance retries, automatic prune linkage and the
// unified execution journal. It also detects completed 0.8.0 deletions that
// were never followed by a successful prune and schedules one cleanup pass;
// it never deletes snapshots.
func migrateMaintenanceV18(ctx context.Context, tx *sql.Tx) error {
	for _, column := range []struct{ table, name, definition string }{
		{"verification_runs", "trigger", "TEXT NOT NULL DEFAULT '' CHECK(trigger IN ('','manual','scheduled'))"},
		{"verification_runs", "attempts", "INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0)"},
		{"verification_runs", "next_attempt_at", "INTEGER"},
		{"verification_runs", "notes", "TEXT NOT NULL DEFAULT ''"},
		{"retention_runs", "attempts", "INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0)"},
		{"retention_runs", "next_attempt_at", "INTEGER"},
		{"retention_runs", "notes", "TEXT NOT NULL DEFAULT ''"},
		{"retention_runs", "prune_run_id", "TEXT REFERENCES prune_runs(id) ON DELETE SET NULL"},
		{"prune_runs", "origin", "TEXT NOT NULL DEFAULT 'manual' CHECK(origin IN ('manual','retention','upgrade'))"},
		{"prune_runs", "retention_run_id", "TEXT REFERENCES retention_runs(id) ON DELETE SET NULL"},
		{"prune_runs", "attempts", "INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0)"},
		{"prune_runs", "next_attempt_at", "INTEGER"},
		{"prune_runs", "reported_blobs", "INTEGER CHECK(reported_blobs IS NULL OR reported_blobs >= 0)"},
		{"prune_runs", "reported_size", "TEXT CHECK(reported_size IS NULL OR length(reported_size) <= 64)"},
		{"prune_runs", "retry_pending", "INTEGER NOT NULL DEFAULT 0 CHECK(retry_pending IN (0,1))"},
		{"prune_runs", "notes", "TEXT NOT NULL DEFAULT ''"},
		{"schedule_runs", "notes", "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := addColumnIfMissing(ctx, tx, column.table, column.name, column.definition); err != nil {
			return err
		}
	}
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS restore_runs (
			id TEXT PRIMARY KEY,
			snapshot_id TEXT NOT NULL,
			source_id TEXT NOT NULL DEFAULT '',
			repository_id TEXT NOT NULL,
			trigger TEXT NOT NULL DEFAULT 'manual' CHECK(trigger IN ('manual','scheduled')),
			state TEXT NOT NULL CHECK(state IN ('queued','running','passed','failed','interrupted')),
			created_at INTEGER NOT NULL,
			started_at INTEGER,
			finished_at INTEGER,
			files INTEGER NOT NULL DEFAULT 0 CHECK(files >= 0),
			bytes INTEGER NOT NULL DEFAULT 0 CHECK(bytes >= 0),
			selection TEXT NOT NULL DEFAULT '',
			detail TEXT NOT NULL DEFAULT '',
			notes TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS restore_repository_latest ON restore_runs(repository_id, created_at DESC, id DESC)`,
		`CREATE INDEX IF NOT EXISTS restore_snapshot_latest ON restore_runs(snapshot_id, created_at DESC, id DESC)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS prune_open_repository ON prune_runs(repository_id) WHERE state IN ('queued','running') OR retry_pending=1`,
		`CREATE INDEX IF NOT EXISTS prune_pending_retry ON prune_runs(next_attempt_at) WHERE state='failed' AND retry_pending=1`,
		`CREATE INDEX IF NOT EXISTS retention_next_attempt ON retention_runs(next_attempt_at) WHERE state='queued'`,
		`CREATE INDEX IF NOT EXISTS verification_next_attempt ON verification_runs(next_attempt_at) WHERE state='queued'`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("v18 maintenance migration: %w", err)
		}
	}
	// A 0.8.0 installation could finish forget operations and leave prune to
	// the operator. Detect exact durable deletions not followed by a passed
	// prune and queue a single cleanup per repository, leaving snapshots and
	// policy untouched.
	rows, err := tx.QueryContext(ctx, `SELECT r.repository_id,r.id,r.trigger
		FROM retention_runs r
		WHERE EXISTS (
			SELECT 1 FROM retention_items i WHERE i.run_id=r.id AND i.state IN ('done','restic_removed')
			AND NOT EXISTS (
				SELECT 1 FROM prune_runs p WHERE p.repository_id=r.repository_id AND p.state='passed'
				AND COALESCE(p.finished_at,p.created_at) >= i.updated_at
			)
		)
		AND NOT EXISTS (
			SELECT 1 FROM prune_runs p WHERE p.repository_id=r.repository_id
			AND (p.state IN ('queued','running') OR p.retry_pending=1)
		)
		ORDER BY r.created_at DESC,r.id DESC`)
	if err != nil {
		return err
	}
	type upgradeCleanup struct{ repositoryID, runID, trigger string }
	var cleanups []upgradeCleanup
	seen := map[string]bool{}
	for rows.Next() {
		var item upgradeCleanup
		if err = rows.Scan(&item.repositoryID, &item.runID, &item.trigger); err != nil {
			_ = rows.Close()
			return err
		}
		if !seen[item.repositoryID] {
			seen[item.repositoryID] = true
			cleanups = append(cleanups, item)
		}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	now := time.Now().UTC().UnixMilli()
	for _, item := range cleanups {
		trigger := "manual"
		if item.trigger == "scheduled" {
			trigger = "scheduled"
		}
		var pruneID string
		err = tx.QueryRowContext(ctx, `INSERT INTO prune_runs(id,repository_id,trigger,state,created_at,detail,origin,retention_run_id)
			VALUES(lower(hex(randomblob(16))),?,?,'queued',?,?,'upgrade',?)
			ON CONFLICT DO NOTHING RETURNING id`,
			item.repositoryID, trigger, now,
			"Автоматический prune после обновления с 0.8.0: найдены завершённые удаления без последующей очистки.",
			item.runID).Scan(&pruneID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("v18 pending prune migration: %w", err)
		}
		if _, err = tx.ExecContext(ctx, `UPDATE retention_runs SET prune_run_id=?
			WHERE repository_id=? AND prune_run_id IS NULL
			AND EXISTS (
				SELECT 1 FROM retention_items i WHERE i.run_id=retention_runs.id AND i.state IN ('done','restic_removed')
				AND NOT EXISTS (
					SELECT 1 FROM prune_runs p WHERE p.repository_id=retention_runs.repository_id
					AND p.state='passed' AND COALESCE(p.finished_at,p.created_at) >= i.updated_at
				)
			)`, pruneID, item.repositoryID); err != nil {
			return err
		}
	}
	return nil
}

package catalog

import (
	"context"
	"database/sql"
	"fmt"
)

func migrateRetentionV17(ctx context.Context, tx sqlRunner) error {
	hasPinned := false
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(file_snapshots)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var defaultValue sql.NullString
		if err = rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		if name == "pinned" {
			hasPinned = true
		}
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if !hasPinned {
		if _, err = tx.ExecContext(ctx, `ALTER TABLE file_snapshots ADD COLUMN pinned INTEGER NOT NULL DEFAULT 0 CHECK(pinned IN (0,1))`); err != nil {
			return fmt.Errorf("v17 pinned snapshot migration: %w", err)
		}
	}
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS job_retention_policies (
			job_id TEXT PRIMARY KEY REFERENCES schedule_entries(id) ON DELETE CASCADE,
			enabled INTEGER NOT NULL DEFAULT 0 CHECK(enabled IN (0,1)),
			keep_last INTEGER NOT NULL DEFAULT 0 CHECK(keep_last BETWEEN 0 AND 10000),
			daily_days INTEGER NOT NULL DEFAULT 0 CHECK(daily_days BETWEEN 0 AND 36500),
			weekly_weeks INTEGER NOT NULL DEFAULT 0 CHECK(weekly_weeks BETWEEN 0 AND 5200),
			monthly_months INTEGER NOT NULL DEFAULT 0 CHECK(monthly_months BETWEEN 0 AND 1200),
			yearly_years INTEGER NOT NULL DEFAULT 0 CHECK(yearly_years BETWEEN 0 AND 200),
			min_age_days INTEGER NOT NULL DEFAULT 0 CHECK(min_age_days BETWEEN 0 AND 36500),
			timezone TEXT NOT NULL DEFAULT 'UTC',
			schedule_interval_hours INTEGER NOT NULL DEFAULT 0 CHECK(schedule_interval_hours BETWEEN 0 AND 8760),
			next_run INTEGER,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS retention_runs (
			id TEXT PRIMARY KEY,
			job_id TEXT NOT NULL REFERENCES schedule_entries(id) ON DELETE RESTRICT,
			repository_id TEXT NOT NULL REFERENCES storage_repositories(id) ON DELETE RESTRICT,
			source_id TEXT NOT NULL REFERENCES sources(id) ON DELETE RESTRICT,
			trigger TEXT NOT NULL CHECK(trigger IN ('manual','scheduled')),
			state TEXT NOT NULL CHECK(state IN ('queued','running','passed','failed','interrupted')),
			policy_json TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			started_at INTEGER,
			finished_at INTEGER,
			planned_delete INTEGER NOT NULL DEFAULT 0,
			deleted_count INTEGER NOT NULL DEFAULT 0,
			detail TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS retention_active_job ON retention_runs(job_id) WHERE state IN ('queued','running')`,
		`CREATE INDEX IF NOT EXISTS retention_job_latest ON retention_runs(job_id, created_at DESC, id DESC)`,
		`CREATE INDEX IF NOT EXISTS retention_repository_latest ON retention_runs(repository_id, created_at DESC, id DESC)`,
		`CREATE TABLE IF NOT EXISTS retention_items (
			run_id TEXT NOT NULL REFERENCES retention_runs(id) ON DELETE CASCADE,
			snapshot_id TEXT NOT NULL,
			restic_id TEXT NOT NULL,
			marker_id TEXT NOT NULL,
			source_id TEXT NOT NULL,
			committed_at TEXT NOT NULL,
			state TEXT NOT NULL CHECK(state IN ('planned','marker_removed','restic_removed','done','skipped','failed')),
			detail TEXT NOT NULL DEFAULT '',
			updated_at INTEGER NOT NULL,
			PRIMARY KEY(run_id,snapshot_id)
		)`,
		`CREATE TABLE IF NOT EXISTS prune_runs (
			id TEXT PRIMARY KEY,
			repository_id TEXT NOT NULL REFERENCES storage_repositories(id) ON DELETE RESTRICT,
			trigger TEXT NOT NULL CHECK(trigger IN ('manual','scheduled')),
			state TEXT NOT NULL CHECK(state IN ('queued','running','passed','failed','interrupted')),
			created_at INTEGER NOT NULL,
			started_at INTEGER,
			finished_at INTEGER,
			detail TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS prune_active_repository ON prune_runs(repository_id) WHERE state IN ('queued','running')`,
		`CREATE INDEX IF NOT EXISTS prune_repository_latest ON prune_runs(repository_id, created_at DESC, id DESC)`,
	} {
		if _, err = tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("v17 retention migration: %w", err)
		}
	}
	return nil
}

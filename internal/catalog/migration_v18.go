package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

func execAll(ctx context.Context, tx sqlRunner, statements ...string) error {
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// migrateMaintenanceV18 introduces durable maintenance retries, automatic
// prune, historical operation metadata and the unified execution journal.
// Foreign keys are temporarily disabled by migrate() around this transaction
// so operation tables can be rebuilt without losing history when a job or
// snapshot is removed later.
func migrateMaintenanceV18(ctx context.Context, tx sqlRunner) error {
	if err := execAll(ctx, tx,
		// schedule_runs keeps historical attempt metadata and no longer
		// references the mutable job row. Old rows keep empty labels.
		`CREATE TABLE schedule_runs_new (
			id TEXT PRIMARY KEY,
			schedule_id TEXT NOT NULL,
			state TEXT NOT NULL,
			started_at TEXT NOT NULL,
			finished_at TEXT,
			failure_code TEXT NOT NULL DEFAULT '',
			operation_id TEXT REFERENCES backup_operations(id),
			attempt INTEGER NOT NULL DEFAULT 1,
			failure_stage TEXT NOT NULL DEFAULT '',
			failure_detail TEXT NOT NULL DEFAULT '',
			next_retry_unix INTEGER,
			notes TEXT NOT NULL DEFAULT '',
			job_name TEXT NOT NULL DEFAULT '',
			source_id TEXT NOT NULL DEFAULT '',
			source_name TEXT NOT NULL DEFAULT '',
			repository_id TEXT NOT NULL DEFAULT '',
			repository_name TEXT NOT NULL DEFAULT '',
			snapshot_id TEXT NOT NULL DEFAULT ''
		)`,
		`INSERT INTO schedule_runs_new(id,schedule_id,state,started_at,finished_at,failure_code,operation_id,attempt,
			failure_stage,failure_detail,next_retry_unix)
		 SELECT id,schedule_id,state,started_at,finished_at,COALESCE(failure_code,''),operation_id,attempt,
			COALESCE(failure_stage,''),COALESCE(failure_detail,''),next_retry_unix FROM schedule_runs`,
		// backup_operations historical rows must also survive job removal.
		`CREATE TABLE backup_operations_new (
			id TEXT PRIMARY KEY,
			schedule_id TEXT NOT NULL,
			trigger TEXT NOT NULL CHECK(trigger IN ('scheduled','manual')),
			requested_unix INTEGER NOT NULL,
			planned_unix INTEGER NOT NULL,
			state TEXT NOT NULL CHECK(state IN ('running','waiting','completed','failed','cancelled')),
			attempt INTEGER NOT NULL DEFAULT 0,
			ready_unix INTEGER,
			last_run_id TEXT REFERENCES schedule_runs(id),
			recover_run_id TEXT REFERENCES schedule_runs(id),
			failure_code TEXT NOT NULL DEFAULT '',
			finished_at TEXT
		)`,
		`INSERT INTO backup_operations_new(id,schedule_id,trigger,requested_unix,planned_unix,state,attempt,ready_unix,
			last_run_id,recover_run_id,failure_code,finished_at)
		 SELECT id,schedule_id,trigger,requested_unix,planned_unix,state,attempt,ready_unix,
			last_run_id,recover_run_id,COALESCE(failure_code,''),finished_at FROM backup_operations`,
		// retention_runs and prune_runs reference each other; both are rebuilt.
		`CREATE TABLE retention_runs_new (
			id TEXT PRIMARY KEY,
			job_id TEXT NOT NULL,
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
			detail TEXT NOT NULL DEFAULT '',
			attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0),
			next_attempt_at INTEGER,
			notes TEXT NOT NULL DEFAULT '',
			prune_run_id TEXT REFERENCES prune_runs(id) ON DELETE SET NULL,
			job_name TEXT NOT NULL DEFAULT '',
			source_name TEXT NOT NULL DEFAULT '',
			repository_name TEXT NOT NULL DEFAULT ''
		)`,
		`INSERT INTO retention_runs_new(id,job_id,repository_id,source_id,trigger,state,policy_json,created_at,
			started_at,finished_at,planned_delete,deleted_count,detail)
		 SELECT id,job_id,repository_id,source_id,trigger,state,policy_json,created_at,
			started_at,finished_at,planned_delete,deleted_count,detail FROM retention_runs`,
		`CREATE TABLE prune_runs_new (
			id TEXT PRIMARY KEY,
			repository_id TEXT NOT NULL REFERENCES storage_repositories(id) ON DELETE RESTRICT,
			trigger TEXT NOT NULL CHECK(trigger IN ('manual','scheduled')),
			state TEXT NOT NULL CHECK(state IN ('queued','running','passed','failed','interrupted')),
			created_at INTEGER NOT NULL,
			started_at INTEGER,
			finished_at INTEGER,
			detail TEXT NOT NULL DEFAULT '',
			origin TEXT NOT NULL DEFAULT 'manual' CHECK(origin IN ('manual','retention','upgrade')),
			retention_run_id TEXT REFERENCES retention_runs(id) ON DELETE SET NULL,
			attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0),
			next_attempt_at INTEGER,
			reported_blobs INTEGER CHECK(reported_blobs IS NULL OR reported_blobs >= 0),
			reported_size TEXT CHECK(reported_size IS NULL OR length(reported_size) <= 64),
			retry_pending INTEGER NOT NULL DEFAULT 0 CHECK(retry_pending IN (0,1)),
			notes TEXT NOT NULL DEFAULT '',
			repository_name TEXT NOT NULL DEFAULT ''
		)`,
		`INSERT INTO prune_runs_new(id,repository_id,trigger,state,created_at,started_at,finished_at,detail)
		 SELECT id,repository_id,trigger,state,created_at,started_at,finished_at,detail FROM prune_runs`,
		// verification_runs history keeps the original snapshot ID without a
		// foreign key to the mutable snapshots table.
		`CREATE TABLE verification_runs_new (
			id TEXT PRIMARY KEY,
			repository_id TEXT NOT NULL REFERENCES storage_repositories(id),
			snapshot_id TEXT,
			kind TEXT NOT NULL CHECK(kind IN ('metadata','data','restore')),
			state TEXT NOT NULL CHECK(state IN ('queued','running','passed','failed','interrupted')),
			queued_at INTEGER NOT NULL,
			started_at INTEGER,
			finished_at INTEGER,
			detail TEXT NOT NULL DEFAULT '',
			progress REAL CHECK(progress BETWEEN 0 AND 1),
			files INTEGER,
			bytes INTEGER,
			selection TEXT NOT NULL DEFAULT '',
			trigger TEXT NOT NULL DEFAULT '' CHECK(trigger IN ('','manual','scheduled')),
			attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0),
			next_attempt_at INTEGER,
			notes TEXT NOT NULL DEFAULT '',
			job_id TEXT NOT NULL DEFAULT '',
			job_name TEXT NOT NULL DEFAULT '',
			source_id TEXT NOT NULL DEFAULT '',
			source_name TEXT NOT NULL DEFAULT '',
			repository_name TEXT NOT NULL DEFAULT '',
			CHECK((snapshot_id IS NOT NULL) = (kind = 'restore'))
		)`,
		`INSERT INTO verification_runs_new(id,repository_id,snapshot_id,kind,state,queued_at,started_at,finished_at,
			detail,progress,files,bytes,selection)
		 SELECT id,repository_id,snapshot_id,kind,state,queued_at,started_at,finished_at,
			detail,progress,files,bytes,selection FROM verification_runs`,
		`DROP TABLE schedule_runs`,
		`DROP TABLE backup_operations`,
		`DROP TABLE prune_runs`,
		`DROP TABLE retention_runs`,
		`DROP TABLE verification_runs`,
		`ALTER TABLE schedule_runs_new RENAME TO schedule_runs`,
		`ALTER TABLE backup_operations_new RENAME TO backup_operations`,
		`ALTER TABLE retention_runs_new RENAME TO retention_runs`,
		`ALTER TABLE prune_runs_new RENAME TO prune_runs`,
		`ALTER TABLE verification_runs_new RENAME TO verification_runs`,
		`CREATE INDEX schedule_runs_recent ON schedule_runs(started_at DESC)`,
		`CREATE INDEX schedule_runs_for_task ON schedule_runs(schedule_id,started_at DESC)`,
		`CREATE UNIQUE INDEX schedule_runs_attempt ON schedule_runs(operation_id,attempt) WHERE operation_id IS NOT NULL`,
		`CREATE UNIQUE INDEX backup_operations_active ON backup_operations(schedule_id) WHERE state IN ('running','waiting')`,
		`CREATE UNIQUE INDEX retention_active_job ON retention_runs(job_id) WHERE state IN ('queued','running')`,
		`CREATE INDEX retention_job_latest ON retention_runs(job_id,created_at DESC,id DESC)`,
		`CREATE INDEX retention_repository_latest ON retention_runs(repository_id,created_at DESC,id DESC)`,
		`CREATE INDEX retention_next_attempt ON retention_runs(next_attempt_at) WHERE state='queued'`,
		`CREATE UNIQUE INDEX prune_active_repository ON prune_runs(repository_id) WHERE state IN ('queued','running')`,
		`CREATE UNIQUE INDEX prune_open_repository ON prune_runs(repository_id) WHERE state IN ('queued','running') OR retry_pending=1`,
		`CREATE INDEX prune_repository_latest ON prune_runs(repository_id,created_at DESC,id DESC)`,
		`CREATE INDEX prune_pending_retry ON prune_runs(next_attempt_at) WHERE state='failed' AND retry_pending=1`,
		`CREATE UNIQUE INDEX verification_active_repository ON verification_runs(repository_id) WHERE state IN ('queued','running')`,
		`CREATE INDEX verification_repository_latest ON verification_runs(repository_id,kind,queued_at DESC,id DESC)`,
		`CREATE INDEX verification_snapshot_latest ON verification_runs(snapshot_id,queued_at DESC,id DESC) WHERE snapshot_id IS NOT NULL`,
		`CREATE INDEX verification_next_attempt ON verification_runs(next_attempt_at) WHERE state='queued'`,
		// Preserve the snapshot link of existing backup attempts before their
		// catalog rows can be removed by rotation.
		`UPDATE schedule_runs SET snapshot_id=(
			SELECT f.snapshot_id FROM file_snapshots f WHERE f.run_id=schedule_runs.id LIMIT 1
		 ) WHERE snapshot_id='' AND EXISTS(SELECT 1 FROM file_snapshots f WHERE f.run_id=schedule_runs.id)`,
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
			notes TEXT NOT NULL DEFAULT '',
			job_id TEXT NOT NULL DEFAULT '',
			job_name TEXT NOT NULL DEFAULT '',
			source_name TEXT NOT NULL DEFAULT '',
			repository_name TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS restore_repository_latest ON restore_runs(repository_id, created_at DESC, id DESC)`,
		`CREATE INDEX IF NOT EXISTS restore_snapshot_latest ON restore_runs(snapshot_id, created_at DESC, id DESC)`,
	); err != nil {
		return fmt.Errorf("v18 maintenance migration: %w", err)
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

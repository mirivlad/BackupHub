package catalog

import (
	"context"
	"os"
	"testing"
)

func TestMigrationV18SeedsPendingPruneOnlyForUnpruned080Deletions(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := "2026-12-20T12:00:00Z"
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO sources(id,kind,display_name,endpoint,settings_json,created_at) VALUES('source-1','local','Source','','{}',?)`, []any{now}},
		{`INSERT INTO datasets(id,source_id,display_name,locator) VALUES('dataset-1','source-1','Source','')`, nil},
		{`INSERT INTO storage_repositories(id,display_name,path,mount_path,created_at,password_mode) VALUES('second','Second','/tmp/second','',?,'password')`, []any{now}},
		{`INSERT INTO schedule_entries(id,dataset_id,kind,interval_seconds,next_run_unix,enabled,created_at) VALUES('job-1','dataset-1','backup',300,1,1,?)`, []any{now}},
		{`INSERT INTO schedule_repositories(schedule_id,repository_id) VALUES('job-1','primary')`, nil},
		{`INSERT INTO retention_runs(id,job_id,repository_id,source_id,trigger,state,policy_json,created_at,started_at,finished_at,planned_delete,deleted_count,detail)
			VALUES('run-unpruned','job-1','primary','source-1','manual','passed','{}',1000,1100,2000,1,1,'done')`, nil},
		{`INSERT INTO retention_items(run_id,snapshot_id,restic_id,marker_id,source_id,committed_at,state,detail,updated_at)
			VALUES('run-unpruned','snap-1','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','source-1',?, 'done','',3000)`, []any{now}},
		{`INSERT INTO retention_runs(id,job_id,repository_id,source_id,trigger,state,policy_json,created_at,started_at,finished_at,planned_delete,deleted_count,detail)
			VALUES('run-pruned','job-1','second','source-1','scheduled','passed','{}',1500,1600,1700,1,1,'done')`, nil},
		{`INSERT INTO retention_items(run_id,snapshot_id,restic_id,marker_id,source_id,committed_at,state,detail,updated_at)
			VALUES('run-pruned','snap-2','cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc','dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd','source-1',?, 'done','',5000)`, []any{now}},
		{`INSERT INTO prune_runs(id,repository_id,trigger,state,created_at,started_at,finished_at,detail)
			VALUES('prune-old','second','manual','passed',6000,6100,7000,'old manual prune')`, nil},
	} {
		if _, err = c.DB.ExecContext(ctx, statement.query, statement.args...); err != nil {
			_ = c.Close()
			t.Fatalf("v17 fixture insert: %v", err)
		}
	}
	for _, statement := range []string{
		"DROP TABLE restore_runs",
		"DROP INDEX IF EXISTS prune_open_repository",
		"DROP INDEX IF EXISTS prune_pending_retry",
		"DROP INDEX IF EXISTS retention_next_attempt",
		"DROP INDEX IF EXISTS verification_next_attempt",
		"ALTER TABLE verification_runs DROP COLUMN trigger",
		"ALTER TABLE verification_runs DROP COLUMN attempts",
		"ALTER TABLE verification_runs DROP COLUMN next_attempt_at",
		"ALTER TABLE verification_runs DROP COLUMN notes",
		"ALTER TABLE retention_runs DROP COLUMN attempts",
		"ALTER TABLE retention_runs DROP COLUMN next_attempt_at",
		"ALTER TABLE retention_runs DROP COLUMN notes",
		"ALTER TABLE retention_runs DROP COLUMN prune_run_id",
		"ALTER TABLE prune_runs DROP COLUMN origin",
		"ALTER TABLE prune_runs DROP COLUMN retention_run_id",
		"ALTER TABLE prune_runs DROP COLUMN attempts",
		"ALTER TABLE prune_runs DROP COLUMN next_attempt_at",
		"ALTER TABLE prune_runs DROP COLUMN reported_blobs",
		"ALTER TABLE prune_runs DROP COLUMN reported_size",
		"ALTER TABLE prune_runs DROP COLUMN retry_pending",
		"ALTER TABLE prune_runs DROP COLUMN notes",
		"ALTER TABLE schedule_runs DROP COLUMN notes",
		"PRAGMA user_version=17",
	} {
		if _, err = c.DB.ExecContext(ctx, statement); err != nil {
			_ = c.Close()
			t.Fatalf("prepare v17 fixture (%s): %v", statement, err)
		}
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	migrated, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	var version int
	if err = migrated.DB.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != SchemaVersion {
		t.Fatalf("schema not migrated: %d %v", version, err)
	}
	var id, repositoryID, trigger, state, origin, retentionRunID, detail string
	if err = migrated.DB.QueryRowContext(ctx, `SELECT id,repository_id,trigger,state,origin,COALESCE(retention_run_id,''),detail FROM prune_runs WHERE origin='upgrade'`).
		Scan(&id, &repositoryID, &trigger, &state, &origin, &retentionRunID, &detail); err != nil {
		t.Fatal(err)
	}
	if repositoryID != "primary" || trigger != "manual" || state != "queued" || origin != "upgrade" ||
		retentionRunID != "run-unpruned" || detail == "" || id == "prune-old" {
		t.Fatalf("unexpected seeded pending prune: id=%s repo=%s trigger=%s state=%s origin=%s run=%s detail=%s",
			id, repositoryID, trigger, state, origin, retentionRunID, detail)
	}
	var linkedPrimary, linkedSecond string
	if err = migrated.DB.QueryRowContext(ctx, "SELECT COALESCE(prune_run_id,'') FROM retention_runs WHERE id='run-unpruned'").Scan(&linkedPrimary); err != nil || linkedPrimary != id {
		t.Fatalf("seeded prune was not linked to unpruned retention: %q %v", linkedPrimary, err)
	}
	if err = migrated.DB.QueryRowContext(ctx, "SELECT COALESCE(prune_run_id,'') FROM retention_runs WHERE id='run-pruned'").Scan(&linkedSecond); err != nil || linkedSecond != "" {
		t.Fatalf("already pruned retention was unexpectedly linked: %q %v", linkedSecond, err)
	}
	var itemCount int
	if err = migrated.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM retention_items").Scan(&itemCount); err != nil || itemCount != 2 {
		t.Fatalf("migration lost retention items: %d %v", itemCount, err)
	}
	var secondPrunes int
	if err = migrated.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM prune_runs WHERE repository_id='second'").Scan(&secondPrunes); err != nil || secondPrunes != 1 {
		t.Fatalf("migration added duplicate prune for already cleaned repository: %d %v", secondPrunes, err)
	}
	if _, err = migrated.DB.ExecContext(ctx, "SELECT COUNT(*) FROM restore_runs"); err != nil {
		t.Fatalf("restore journal table missing after migration: %v", err)
	}
}

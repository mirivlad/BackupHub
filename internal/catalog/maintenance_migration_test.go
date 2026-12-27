package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func downgradeCatalogToV17(t *testing.T, c *Catalog) {
	t.Helper()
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
		"ALTER TABLE verification_runs DROP COLUMN job_id",
		"ALTER TABLE verification_runs DROP COLUMN job_name",
		"ALTER TABLE verification_runs DROP COLUMN source_id",
		"ALTER TABLE verification_runs DROP COLUMN source_name",
		"ALTER TABLE verification_runs DROP COLUMN repository_name",
		"ALTER TABLE retention_runs DROP COLUMN attempts",
		"ALTER TABLE retention_runs DROP COLUMN next_attempt_at",
		"ALTER TABLE retention_runs DROP COLUMN notes",
		"ALTER TABLE retention_runs DROP COLUMN prune_run_id",
		"ALTER TABLE retention_runs DROP COLUMN job_name",
		"ALTER TABLE retention_runs DROP COLUMN source_name",
		"ALTER TABLE retention_runs DROP COLUMN repository_name",
		"ALTER TABLE prune_runs DROP COLUMN origin",
		"ALTER TABLE prune_runs DROP COLUMN retention_run_id",
		"ALTER TABLE prune_runs DROP COLUMN attempts",
		"ALTER TABLE prune_runs DROP COLUMN next_attempt_at",
		"ALTER TABLE prune_runs DROP COLUMN reported_blobs",
		"ALTER TABLE prune_runs DROP COLUMN reported_size",
		"ALTER TABLE prune_runs DROP COLUMN retry_pending",
		"ALTER TABLE prune_runs DROP COLUMN notes",
		"ALTER TABLE prune_runs DROP COLUMN repository_name",
		"ALTER TABLE schedule_runs DROP COLUMN notes",
		"ALTER TABLE schedule_runs DROP COLUMN job_name",
		"ALTER TABLE schedule_runs DROP COLUMN source_id",
		"ALTER TABLE schedule_runs DROP COLUMN source_name",
		"ALTER TABLE schedule_runs DROP COLUMN repository_id",
		"ALTER TABLE schedule_runs DROP COLUMN repository_name",
		"ALTER TABLE schedule_runs DROP COLUMN snapshot_id",
		"PRAGMA user_version=17",
	} {
		if _, err := c.DB.ExecContext(context.Background(), statement); err != nil {
			t.Fatalf("prepare v17 fixture (%s): %v", statement, err)
		}
	}
}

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
		{`INSERT INTO snapshots(id,dataset_id,repository_id,state,manifest_ref,created_at)
			VALUES('old-snapshot','dataset-1','primary','committed','old-marker',?)`, []any{now}},
		{`INSERT INTO schedule_runs(id,schedule_id,state,started_at,finished_at,failure_code)
			VALUES('old-run','job-1','completed',?,?,'')`, []any{now, now}},
		{`INSERT INTO file_snapshots(snapshot_id,source_id,restic_id,root_path,committed_at,verification,fidelity,consistency,run_id)
			VALUES('old-snapshot','source-1','eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee','/tmp/source',?,'data_sha256_verified','basic_metadata','best_effort','old-run')`, []any{now}},
		{`INSERT INTO verification_runs(id,repository_id,snapshot_id,kind,state,queued_at,started_at,finished_at,detail,selection)
			VALUES('old-check','primary','old-snapshot','restore','passed',1000,1100,1200,'old check','proof.txt')`, nil},
	} {
		if _, err = c.DB.ExecContext(ctx, statement.query, statement.args...); err != nil {
			_ = c.Close()
			t.Fatalf("v17 fixture insert: %v", err)
		}
	}
	downgradeCatalogToV17(t, c)
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	migrated, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	var version, foreignKeys int
	if err = migrated.DB.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != SchemaVersion {
		t.Fatalf("schema not migrated: %d %v", version, err)
	}
	if err = migrated.DB.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		t.Fatalf("foreign_keys was not restored after migration: %d %v", foreignKeys, err)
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
	var oldSnapshot, jobName, sourceID, sourceName, repoID, repoName string
	if err = migrated.DB.QueryRowContext(ctx, `SELECT snapshot_id,job_name,source_id,source_name,repository_id,repository_name FROM schedule_runs WHERE id='old-run'`).
		Scan(&oldSnapshot, &jobName, &sourceID, &sourceName, &repoID, &repoName); err != nil {
		t.Fatal(err)
	}
	if oldSnapshot != "old-snapshot" || jobName != "" || sourceID != "" || sourceName != "" || repoID != "" || repoName != "" {
		t.Fatalf("old schedule run metadata was lost or invented: snapshot=%q job=%q source=%q/%q repo=%q/%q",
			oldSnapshot, jobName, sourceID, sourceName, repoID, repoName)
	}
	var checkWindow, checkSource, checkRepo, checkSnapshot string
	if err = migrated.DB.QueryRowContext(ctx, `SELECT job_name,source_name,repository_name,snapshot_id FROM verification_runs WHERE id='old-check'`).
		Scan(&checkWindow, &checkSource, &checkRepo, &checkSnapshot); err != nil {
		t.Fatal(err)
	}
	if checkWindow != "" || checkSource != "" || checkRepo != "" || checkSnapshot != "old-snapshot" {
		t.Fatalf("old verification labels were invented or snapshot id lost: %q %q %q %q", checkWindow, checkSource, checkRepo, checkSnapshot)
	}
	if _, err = migrated.DB.ExecContext(ctx, `DELETE FROM file_snapshots WHERE snapshot_id='old-snapshot'`); err != nil {
		t.Fatal(err)
	}
	if _, err = migrated.DB.ExecContext(ctx, `DELETE FROM snapshots WHERE id='old-snapshot'`); err != nil {
		t.Fatalf("verification history kept a blocking snapshot foreign key: %v", err)
	}
	var survivingHistory int
	if err = migrated.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM verification_runs WHERE id='old-check'`).Scan(&survivingHistory); err != nil || survivingHistory != 1 {
		t.Fatalf("verification history disappeared with snapshot: %d %v", survivingHistory, err)
	}
	rows, err := migrated.DB.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	if rows.Next() {
		_ = rows.Close()
		t.Fatal("foreign key check failed after v18 migration")
	}
	if err = rows.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationV18ForeignCheckFailureRollsBackAndRestoresForeignKeys(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	instanceID := c.InstanceID
	if _, err = c.DB.ExecContext(ctx, `INSERT INTO sources(id,kind,display_name,endpoint,settings_json,created_at)
		VALUES('keep-source','local','Keep source','','{}','2026-12-20T12:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	downgradeCatalogToV17(t, c)
	if _, err = c.DB.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		t.Fatal(err)
	}
	if _, err = c.DB.ExecContext(ctx, `INSERT INTO verification_runs(id,repository_id,snapshot_id,kind,state,queued_at)
		VALUES('broken-fk','missing-storage',NULL,'metadata','passed',1000)`); err != nil {
		t.Fatal(err)
	}
	if _, err = c.DB.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		t.Fatal(err)
	}
	err = migrate(ctx, c.DB)
	if err == nil || !strings.Contains(err.Error(), "foreign key check failed during migration") || !strings.Contains(err.Error(), "verification_runs") {
		_ = c.Close()
		t.Fatalf("migration accepted foreign key violation: %v", err)
	}
	var foreignKeys, version int
	if err = c.DB.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		_ = c.Close()
		t.Fatalf("foreign_keys was not restored after failed migration: %d %v", foreignKeys, err)
	}
	if err = c.DB.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 17 {
		_ = c.Close()
		t.Fatalf("user_version changed despite failed migration: %d %v", version, err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if err = raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 17 {
		t.Fatalf("failed migration was committed: user_version=%d err=%v", version, err)
	}
	var restoreTables, sourceCount, brokenRows int
	var instance string
	if err = raw.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='restore_runs'").Scan(&restoreTables); err != nil || restoreTables != 0 {
		t.Fatalf("v18 table leaked after rollback: %d %v", restoreTables, err)
	}
	if err = raw.QueryRowContext(ctx, "SELECT COUNT(*) FROM sources WHERE id='keep-source' AND display_name='Keep source'").Scan(&sourceCount); err != nil || sourceCount != 1 {
		t.Fatalf("existing data was not preserved: %d %v", sourceCount, err)
	}
	if err = raw.QueryRowContext(ctx, "SELECT COUNT(*) FROM verification_runs WHERE id='broken-fk'").Scan(&brokenRows); err != nil || brokenRows != 1 {
		t.Fatalf("original row lost after rollback: %d %v", brokenRows, err)
	}
	if err = raw.QueryRowContext(ctx, "SELECT instance_id FROM instance WHERE singleton=1").Scan(&instance); err != nil || instance != instanceID {
		t.Fatalf("instance changed after rollback: %q %v", instance, err)
	}
	for _, check := range []struct{ table, column string }{
		{"schedule_runs", "job_name"},
		{"prune_runs", "origin"},
		{"verification_runs", "job_name"},
		{"retention_runs", "attempts"},
	} {
		var columns int
		query := fmt.Sprintf("SELECT COUNT(*) FROM pragma_table_info('%s') WHERE name=?", check.table)
		if err = raw.QueryRowContext(ctx, query, check.column).Scan(&columns); err != nil || columns != 0 {
			t.Fatalf("partial v18 column %s.%s survived rollback: %d %v", check.table, check.column, columns, err)
		}
	}
}

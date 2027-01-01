package catalog

import (
	"os"
	"testing"
)

func TestV18ToV19AddsProgressWithoutTouchingExistingRuns(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"ALTER TABLE schedule_runs DROP COLUMN progress_json",
		"INSERT INTO schedule_runs(id,schedule_id,state,started_at,failure_code,attempt) VALUES('old-run','old-job','failed','2026-12-01T00:00:00Z','source_unavailable',1)",
		"PRAGMA user_version=18",
	} {
		if _, err = c.DB.Exec(statement); err != nil {
			t.Fatalf("prepare v18 fixture: %v", err)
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
	var progress, state, code string
	if err = migrated.DB.QueryRow("SELECT progress_json,state,failure_code FROM schedule_runs WHERE id='old-run'").Scan(&progress, &state, &code); err != nil {
		t.Fatal(err)
	}
	if progress != "" || state != "failed" || code != "source_unavailable" {
		t.Fatalf("existing run changed during migration: progress=%q state=%q code=%q", progress, state, code)
	}
	if _, err = migrated.DB.Exec("UPDATE schedule_runs SET progress_json='{}' WHERE id='old-run'"); err != nil {
		t.Fatalf("progress column missing after migration: %v", err)
	}
}

func TestV19ToV20AddsProgressWithoutTouchingLongNameCatalog(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"ALTER TABLE schedule_runs DROP COLUMN progress_json",
		"INSERT INTO sources(id,kind,display_name,endpoint,settings_json,created_at) VALUES('old-source','local','Old source','','{}','2026-11-01T00:00:00Z')",
		"INSERT INTO datasets(id,source_id,display_name,locator) VALUES('old-source','old-source','Old source','/old')",
		"INSERT INTO snapshots(id,dataset_id,repository_id,state,manifest_ref,created_at) VALUES('old-snapshot','old-source','primary','committed','marker','2026-11-01T00:00:00Z')",
		"INSERT INTO file_snapshots(snapshot_id,source_id,restic_id,root_path,committed_at,verification,fidelity,consistency,name_encoding) VALUES('old-snapshot','old-source','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','/old','2026-11-01T00:00:00Z','data_sha256_verified','basic_metadata','best_effort','')",
		"INSERT INTO schedule_runs(id,schedule_id,state,started_at,failure_code,attempt) VALUES('old-run','old-job','failed','2026-12-01T00:00:00Z','source_unavailable',1)",
		"PRAGMA user_version=19",
	} {
		if _, err = c.DB.Exec(statement); err != nil {
			t.Fatalf("prepare v19 fixture: %v", err)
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
	if err = migrated.DB.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 20 {
		t.Fatalf("schema version = %d, err=%v", version, err)
	}
	var progress, state, code, encoding, resticID string
	if err = migrated.DB.QueryRow("SELECT progress_json,state,failure_code FROM schedule_runs WHERE id='old-run'").Scan(&progress, &state, &code); err != nil {
		t.Fatal(err)
	}
	if progress != "" || state != "failed" || code != "source_unavailable" {
		t.Fatalf("existing run changed during v19->v20 migration: progress=%q state=%q code=%q", progress, state, code)
	}
	if err = migrated.DB.QueryRow("SELECT name_encoding,restic_id FROM file_snapshots WHERE snapshot_id='old-snapshot'").Scan(&encoding, &resticID); err != nil {
		t.Fatal(err)
	}
	if encoding != "" || len(resticID) != 64 {
		t.Fatalf("long-name catalog changed during v19->v20 migration: encoding=%q restic=%q", encoding, resticID)
	}
	if _, err = migrated.DB.Exec("UPDATE schedule_runs SET progress_json='{}' WHERE id='old-run'"); err != nil {
		t.Fatalf("progress column missing after v19->v20 migration: %v", err)
	}
}

func TestV18ToV20AddsBothColumnsInOneMigration(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"ALTER TABLE schedule_runs DROP COLUMN progress_json",
		"INSERT INTO sources(id,kind,display_name,endpoint,settings_json,created_at) VALUES('old-source','local','Old source','','{}','2026-11-01T00:00:00Z')",
		"INSERT INTO datasets(id,source_id,display_name,locator) VALUES('old-source','old-source','Old source','/old')",
		"INSERT INTO snapshots(id,dataset_id,repository_id,state,manifest_ref,created_at) VALUES('old-snapshot','old-source','primary','committed','marker','2026-11-01T00:00:00Z')",
		"INSERT INTO file_snapshots(snapshot_id,source_id,restic_id,root_path,committed_at,verification,fidelity,consistency) VALUES('old-snapshot','old-source','bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','/old','2026-11-01T00:00:00Z','data_sha256_verified','basic_metadata','best_effort')",
		"ALTER TABLE file_snapshots DROP COLUMN name_encoding",
		"INSERT INTO schedule_runs(id,schedule_id,state,started_at,failure_code,attempt) VALUES('old-run','old-job','failed','2026-12-01T00:00:00Z','source_unavailable',1)",
		"PRAGMA user_version=18",
	} {
		if _, err = c.DB.Exec(statement); err != nil {
			t.Fatalf("prepare v18 fixture: %v", err)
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
	if err = migrated.DB.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 20 {
		t.Fatalf("schema version = %d, err=%v", version, err)
	}
	var progress, encoding, resticID string
	if err = migrated.DB.QueryRow("SELECT progress_json FROM schedule_runs WHERE id='old-run'").Scan(&progress); err != nil || progress != "" {
		t.Fatalf("existing run progress=%q err=%v", progress, err)
	}
	if err = migrated.DB.QueryRow("SELECT name_encoding,restic_id FROM file_snapshots WHERE snapshot_id='old-snapshot'").Scan(&encoding, &resticID); err != nil {
		t.Fatal(err)
	}
	if encoding != "" || len(resticID) != 64 {
		t.Fatalf("old snapshot migrated incorrectly: encoding=%q restic=%q", encoding, resticID)
	}
	if _, err = migrated.DB.Exec("UPDATE schedule_runs SET progress_json='{}' WHERE id='old-run'"); err != nil {
		t.Fatalf("progress column missing after v18->v20 migration: %v", err)
	}
	if _, err = migrated.DB.Exec("UPDATE file_snapshots SET name_encoding='' WHERE snapshot_id='old-snapshot'"); err != nil {
		t.Fatalf("name_encoding column missing after v18->v20 migration: %v", err)
	}
}

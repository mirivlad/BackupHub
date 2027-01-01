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

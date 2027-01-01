package catalog

import (
	"os"
	"testing"
)

func TestIndependent119Then73V19ToV20(t *testing.T) {
	d := t.TempDir()
	if err := os.Chmod(d, 0700); err != nil {
		t.Fatal(err)
	}
	c, err := Open(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{`ALTER TABLE schedule_runs DROP COLUMN progress_json`, `INSERT INTO schedule_runs(id,schedule_id,state,started_at) VALUES('existing','job','completed','2027-01-01T00:00:00Z')`, `PRAGMA user_version=19`} {
		if _, err = c.DB.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	c, err = Open(d)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var v int
	var raw string
	var hasEncoding bool
	if err = c.DB.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != 20 {
		t.Fatalf("version=%d err=%v", v, err)
	}
	if err = c.DB.QueryRow(`SELECT progress_json FROM schedule_runs WHERE id='existing'`).Scan(&raw); err != nil || raw != "" {
		t.Fatalf("existing row: %q, %v", raw, err)
	}
	if err = c.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('file_snapshots') WHERE name='name_encoding')`).Scan(&hasEncoding); err != nil || !hasEncoding {
		t.Fatalf("name encoding missing %v", err)
	}
}

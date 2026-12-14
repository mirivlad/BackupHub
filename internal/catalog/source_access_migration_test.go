package catalog

import (
	"os"
	"testing"
)

func TestV15ToV16PreservesRemoteSourceSettings(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	const settings = `{"Host":"files.local","Share":"data","Path":"dir","Username":"test","CaptureMode":"mount_incremental","FullIntervalDays":7,"SMBDialect":"auto","LastSMBDialect":"2.0"}`
	if _, err = c.DB.Exec("INSERT INTO sources(id,kind,display_name,endpoint,settings_json,created_at) VALUES('remote','smb','Remote','files.local',?,'2026-01-01T00:00:00Z')", settings); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"DROP TABLE source_access_checks", "PRAGMA user_version=15"} {
		if _, err = c.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	c, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var got string
	if err = c.DB.QueryRow("SELECT settings_json FROM sources WHERE id='remote'").Scan(&got); err != nil || got != settings {
		t.Fatalf("settings changed: %s %v", got, err)
	}
	if _, err = c.DB.Exec("INSERT INTO source_access_checks VALUES('remote','ok','test','2026-01-02T00:00:00Z')"); err != nil {
		t.Fatal(err)
	}
}

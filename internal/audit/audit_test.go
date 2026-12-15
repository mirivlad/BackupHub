package audit

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/mirivlad/BackupHub/internal/catalog"
)

func TestAuditNamesAtEventTimeAndLegacyFallback(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	c, err := catalog.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	for _, q := range []string{
		"INSERT INTO users(id,username,password_hash,role,created_at) VALUES('u','operator','secret-hash','administrator','2026-01-01')",
		"INSERT INTO sources(id,kind,display_name,endpoint,settings_json,created_at) VALUES('s','sftp','Old name','host','{}','2026-01-01')",
	} {
		if _, err = c.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err = Write(ctx, c.DB, "u", "source.access_checked", "s", "auth_failed", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err = c.DB.Exec("UPDATE sources SET display_name='New name' WHERE id='s'"); err != nil {
		t.Fatal(err)
	}
	if _, err = c.DB.Exec("UPDATE users SET username='renamed',role='viewer' WHERE id='u'"); err != nil {
		t.Fatal(err)
	}
	if _, err = c.DB.Exec("INSERT INTO audit_events(occurred_at,actor,action,resource,metadata_json) VALUES('2026-01-02','u','source.access_checked','s','{}')"); err != nil {
		t.Fatal(err)
	}
	events, err := List(ctx, c.DB, 100, 0)
	if err != nil || len(events) != 2 {
		t.Fatalf("%+v %v", events, err)
	}
	legacy, record := events[0], events[1]
	if legacy.Details.Version != 0 || legacy.Details.ObjectName != "New name" || legacy.Details.Result != "unknown" {
		t.Fatalf("legacy: %+v", legacy)
	}
	if record.Details.Version != 1 || record.Details.ActorName != "operator" || record.Details.ActorRole != "administrator" || record.Details.ObjectName != "Old name" || record.Details.Result != "failed" || record.Details.StatusCode != "auth_failed" {
		t.Fatalf("record: %+v", record)
	}
	older, err := List(ctx, c.DB, 1, legacy.ID)
	if err != nil || len(older) != 1 || older[0].ID != record.ID {
		t.Fatalf("page %+v %v", older, err)
	}
	if _, err = c.DB.Exec("DELETE FROM sources WHERE id='s'"); err != nil {
		t.Fatal(err)
	}
	events, err = List(ctx, c.DB, 100, 0)
	if err != nil || events[0].Details.ObjectName != "" || events[1].Details.ObjectName != "Old name" {
		t.Fatalf("deleted %+v %v", events, err)
	}
	var raw string
	if err = c.DB.QueryRow("SELECT metadata_json FROM audit_events WHERE id=?", record.ID).Scan(&raw); err != nil || strings.Contains(raw, "secret-hash") {
		t.Fatalf("unexpected metadata %s %v", raw, err)
	}
}

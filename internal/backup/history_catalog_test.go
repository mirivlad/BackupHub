package backup

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/mirivlad/BackupHub/internal/catalog"
	"github.com/mirivlad/BackupHub/internal/scheduler"
)

func TestSnapshotCatalogRareSourcePagination(t *testing.T) {
	ctx := context.Background()
	c, err := catalog.Open(privateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	svc := &Service{catalog: c, scheduler: scheduler.New(c, nil)}
	tx, err := c.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, id := range []string{"rare", "frequent", "empty"} {
		if _, err = tx.ExecContext(ctx, "INSERT INTO sources(id,kind,display_name,endpoint,settings_json,created_at) VALUES(?,'local',?,'/tmp','{}','2026-01-01T00:00:00Z')", id, id); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO datasets(id,source_id,display_name,locator) VALUES(?,?,?,'/tmp')", id, id, id); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"rare", "frequent"} {
		if _, err = tx.ExecContext(ctx, "INSERT INTO schedule_entries(id,dataset_id,kind,interval_seconds,next_run_unix,enabled,created_at) VALUES(?,?,'backup',300,0,1,'2026-01-01T00:00:00Z')", "job-"+id, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO schedule_runs(id,schedule_id,state,started_at) VALUES('rare-run','job-rare','completed','2026-01-01T00:00:00Z')"); err != nil {
		t.Fatal(err)
	}
	for i := range 101 {
		if _, err = tx.ExecContext(ctx, "INSERT INTO schedule_runs(id,schedule_id,state,started_at) VALUES(?,'job-frequent','failed','2026-02-01T00:00:00Z')", fmt.Sprintf("run-%03d", i)); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(id, source, at, verification, state string) {
		t.Helper()
		if _, err = tx.ExecContext(ctx, "INSERT INTO snapshots(id,dataset_id,repository_id,state,manifest_ref,created_at) VALUES(?,?,'primary',?,'manifest',?)", id, source, state, at); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO file_snapshots(snapshot_id,source_id,restic_id,root_path,committed_at,verification,fidelity,consistency) VALUES(?,?,'restic','/',?,?,'basic_metadata','best_effort')", id, source, at, verification); err != nil {
			t.Fatal(err)
		}
	}
	insert("rare-1", "rare", "2026-01-01T00:00:00Z", "data_sha256_verified", "committed")
	if _, err = tx.ExecContext(ctx, "UPDATE file_snapshots SET run_id='rare-run' WHERE snapshot_id='rare-1'"); err != nil {
		t.Fatal(err)
	}
	for i := range 501 {
		insert(fmt.Sprintf("frequent-%03d", i), "frequent", time.Date(2026, 2, 1, 0, i, 0, 0, time.UTC).Format(time.RFC3339), "data_sha256_verified", "committed")
	}
	insert("not-committed", "rare", "2026-03-01T00:00:00Z", "data_sha256_verified", "pending")
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	runs, err := svc.SourceRuns(ctx, "rare")
	if err != nil || len(runs) != 1 || runs[0].ID != "rare-run" {
		t.Fatalf("source runs: %+v %v", runs, err)
	}
	jobs, err := svc.ListJobs(ctx)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("jobs: %+v %v", jobs, err)
	}
	for _, job := range jobs {
		if job.ID == "job-rare" && job.LastCopy != "2026-01-01T00:00:00Z" {
			t.Fatalf("job copy: %+v", job)
		}
	}
	page, err := svc.SnapshotPage(ctx, SnapshotFilter{Limit: 50, Offset: 500})
	if err != nil || page.Total != 502 || len(page.Snapshots) != 2 || page.Snapshots[1].ID != "rare-1" {
		t.Fatalf("last page: %+v %v", page, err)
	}
	page, err = svc.SnapshotPage(ctx, SnapshotFilter{SourceID: "rare", RepositoryID: "primary", Verification: "verified", From: "2026-01-01T00:00:00Z", To: "2026-01-02T00:00:00Z", Limit: 50})
	if err != nil || page.Total != 1 || len(page.Snapshots) != 1 || page.Snapshots[0].ID != "rare-1" {
		t.Fatalf("filtered: %+v %v", page, err)
	}
	page, err = svc.SnapshotPage(ctx, SnapshotFilter{Limit: 1, OldestFirst: true})
	if err != nil || page.Total != 502 || len(page.Snapshots) != 1 || page.Snapshots[0].ID != "rare-1" {
		t.Fatalf("ascending: %+v %v", page, err)
	}
	page, err = svc.SnapshotPage(ctx, SnapshotFilter{Limit: 2, GroupBySource: true, OldestFirst: true})
	if err != nil || len(page.Snapshots) != 2 || page.Snapshots[0].SourceID != "frequent" || page.Snapshots[1].SourceID != "frequent" {
		t.Fatalf("grouped: %+v %v", page, err)
	}
	page, err = svc.SnapshotPage(ctx, SnapshotFilter{SourceID: "empty", Limit: 50})
	if err != nil || page.Total != 0 || len(page.Snapshots) != 0 {
		t.Fatalf("empty: %+v %v", page, err)
	}
	summaries, err := svc.SourceSnapshotSummaries(ctx)
	if err != nil || len(summaries) != 2 {
		t.Fatalf("summary: %+v %v", summaries, err)
	}
	for _, s := range summaries {
		if s.SourceID == "rare" && (s.Count != 1 || s.Latest.ID != "rare-1") {
			t.Fatalf("rare: %+v", s)
		}
		if s.SourceID == "frequent" && s.Count != 501 {
			t.Fatalf("frequent: %+v", s)
		}
	}
}

func TestCopyFreshnessFollowsSchedule(t *testing.T) {
	job := BackupJob{Enabled: true, LastCopy: "2026-12-01T03:01:00Z", Schedule: ScheduleProfile{Mode: "cron", CronExpression: "0 3 1 * *", Timezone: "UTC", FirstRun: "2026-01-01T03:00"}}
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	if status, due := jobCopyStatus(job, now); status != "current" || due != "2027-01-01T03:00:00Z" {
		t.Fatalf("%s %s", status, due)
	}
	job.Schedule.CronExpression = "0 3 * * *"
	if status, _ := jobCopyStatus(job, now); status != "overdue" {
		t.Fatal(status)
	}
	job.Running = true
	if status, _ := jobCopyStatus(job, now); status != "pending" {
		t.Fatal(status)
	}
	job.LastCopy = ""
	if status, _ := jobCopyStatus(job, now); status != "missing" {
		t.Fatal(status)
	}
	job.Enabled = false
	if status, _ := jobCopyStatus(job, now); status != "paused" {
		t.Fatal(status)
	}
}

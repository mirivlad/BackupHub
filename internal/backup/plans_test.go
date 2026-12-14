package backup

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestJobWithOwnedSchedule(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic missing")
	}
	svc := serviceFixture(t)
	ctx := context.Background()
	dir := privateDir(t)
	if err := os.WriteFile(dir+"/file.txt", []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	src, err := svc.Create(ctx, CreateSource{Name: "Documents", Kind: "local", Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := svc.ListJobs(ctx)
	if err != nil || len(jobs) != 0 {
		t.Fatalf("source implicitly created job: %v err=%v", jobs, err)
	}
	zone, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	// Always test a future first run, independent of the CI date and DST.
	day := time.Now().In(zone).AddDate(0, 0, 7)
	firstRun := time.Date(day.Year(), day.Month(), day.Day(), 12, 0, 0, 0, zone)
	schedule := ScheduleProfile{Mode: "interval", IntervalValue: 7, IntervalUnit: "days", FirstRun: firstRun.Format("2006-01-02T15:04"), Timezone: zone.String()}
	job, err := svc.CreateJob(ctx, CreateBackupJob{Name: "Every 7 days", SourceID: src.ID, RepositoryID: "primary", Schedule: schedule})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err = svc.ListJobs(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].SourceID != src.ID || jobs[0].Schedule.IntervalValue != 7 || jobs[0].Schedule.FirstRun != schedule.FirstRun {
		t.Fatalf("bad job: %+v err=%v", jobs, err)
	}
	next, err := time.Parse(time.RFC3339, job.NextRun)
	if err != nil || !next.Equal(firstRun) {
		t.Fatalf("incorrect first run %s", job.NextRun)
	}
	var count int
	if err = svc.catalog.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM schedule_profiles WHERE id=?", job.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("no private schedule: %v %d", err, count)
	}
	if err := svc.Pause(ctx, job.ID, false); err != nil {
		t.Fatal(err)
	}
	jobs, err = svc.ListJobs(ctx)
	if err != nil || jobs[0].Enabled {
		t.Fatalf("pause failed: %v", jobs)
	}
}
func TestScheduleValidation(t *testing.T) {
	cases := []ScheduleProfile{
		{Mode: "weekly", DaysOfWeek: "", FirstRun: "2026-11-22T02:00", Timezone: "UTC"},
		{Mode: "weekly", DaysOfWeek: "1,1", FirstRun: "2026-11-22T02:00", Timezone: "UTC"},
		{Mode: "daily", FirstRun: "2026-11-22T02:00", Timezone: "No/SuchTimeZone"},
		{Mode: "interval", IntervalValue: 1, IntervalUnit: "minutes", FirstRun: "2026-11-22T02:00", Timezone: "UTC"},
		{Mode: "interval", IntervalValue: 7, IntervalUnit: "days", FirstRun: "2026-03-29T02:30", Timezone: "Europe/Berlin"},
	}
	for _, p := range cases {
		if _, _, _, err := validateSchedule(p); err == nil {
			t.Errorf("accepted invalid schedule: %+v", p)
		}
	}
}

func TestEditJobKeepsUnavailableRepository(t *testing.T) {
	requireIntegrationRestic(t)
	svc := serviceFixture(t)
	ctx := context.Background()
	path := filepath.Join(privateDir(t), "repo")
	alt, err := svc.RegisterStorage(ctx, "External", path)
	if err != nil {
		t.Fatal(err)
	}
	source, err := svc.Create(ctx, CreateSource{Name: "Local", Kind: "local", Path: privateDir(t)})
	if err != nil {
		t.Fatal(err)
	}
	job := createTestBackupJob(t, svc, ctx, source, alt.ID)
	other := createTestBackupJob(t, svc, ctx, source, PrimaryStorageID)
	if err = os.Rename(path, path+"-offline"); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.repositoryFor(ctx, alt.ID); err == nil {
		t.Fatal("fixture is still available")
	}
	request := CreateBackupJob{Name: "Updated while offline", SourceID: source.ID, RepositoryID: alt.ID, Schedule: job.Schedule}
	updated, err := svc.UpdateJob(ctx, job.ID, request)
	if err != nil || updated.ID != job.ID || updated.RepositoryID != alt.ID {
		t.Fatalf("update retained repository: %+v %v", updated, err)
	}
	if _, err = svc.UpdateJob(ctx, other.ID, request); err == nil {
		t.Fatal("new unavailable destination accepted")
	}
	if _, err = svc.CreateJob(ctx, request); err == nil {
		t.Fatal("new job with unavailable destination accepted")
	}
}

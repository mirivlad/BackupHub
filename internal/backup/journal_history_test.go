package backup

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func intPointer(value int) *int { return &value }

func journalAll(t *testing.T, s *Service, ctx context.Context, filter ExecutionJournalFilter) ExecutionJournalPage {
	t.Helper()
	filter.Limit = 100
	page, err := s.ExecutionJournal(ctx, filter)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestJournalPreservesHistoricalJobSourceAndRepositoryAcrossChangesAndDeletion(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	rootA := privateDir(t)
	if err := os.WriteFile(filepath.Join(rootA, "proof.txt"), []byte("source A"), 0600); err != nil {
		t.Fatal(err)
	}
	rootB := privateDir(t)
	if err := os.WriteFile(filepath.Join(rootB, "proof.txt"), []byte("source B"), 0600); err != nil {
		t.Fatal(err)
	}
	sourceA, err := s.Create(ctx, CreateSource{Name: "Source A", Kind: "local", Path: rootA})
	if err != nil {
		t.Fatal(err)
	}
	sourceB, err := s.Create(ctx, CreateSource{Name: "Source B", Kind: "local", Path: rootB})
	if err != nil {
		t.Fatal(err)
	}
	secondStorage, err := s.RegisterStorage(ctx, "Archive disk 2", filepath.Join(privateDir(t), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	storages, err := s.ListStorages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	storageNames := map[string]string{}
	for _, item := range storages {
		storageNames[item.ID] = item.Name
	}
	schedule := ScheduleProfile{Mode: "interval", IntervalUnit: "minutes", IntervalValue: 5, FirstRun: "2099-01-01T02:00", Timezone: "UTC"}
	job, err := s.CreateJob(ctx, CreateBackupJob{Name: "Historical job A", SourceID: sourceA.ID, RepositoryID: PrimaryStorageID, Schedule: schedule})
	if err != nil {
		t.Fatal(err)
	}
	runBackup(t, s, job.ID)

	if _, err = s.UpdateJob(ctx, job.ID, CreateBackupJob{
		Name: "Historical job B", SourceID: sourceB.ID, RepositoryID: secondStorage.ID, Schedule: schedule,
	}); err != nil {
		t.Fatal(err)
	}
	runBackup(t, s, job.ID)
	if err = s.SelectJobStorage(ctx, job.ID, PrimaryStorageID); err != nil {
		t.Fatal(err)
	}

	page := journalAll(t, s, ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID})
	if page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("expected two historical backup rows: %+v", page)
	}
	type labels struct{ job, source, repository, sourceID, repositoryID string }
	got := map[string]labels{}
	ids := map[string]bool{}
	for _, item := range page.Items {
		ids[item.ID] = true
		got[item.SourceID+"@"+item.RepositoryID] = labels{item.JobName, item.SourceName, item.RepositoryName, item.SourceID, item.RepositoryID}
	}
	if len(ids) != 2 {
		t.Fatalf("duplicate journal rows for changed job: %+v", page.Items)
	}
	for key, want := range map[string]labels{
		sourceA.ID + "@" + PrimaryStorageID: {"Historical job A", "Source A", storageNames[PrimaryStorageID], sourceA.ID, PrimaryStorageID},
		sourceB.ID + "@" + secondStorage.ID: {"Historical job B", "Source B", secondStorage.Name, sourceB.ID, secondStorage.ID},
	} {
		if got[key] != want {
			t.Fatalf("historical labels for %s = %+v, want %+v", key, got[key], want)
		}
	}
	for _, filter := range []struct {
		filter ExecutionJournalFilter
		want   int
	}{
		{ExecutionJournalFilter{JobID: job.ID}, 2},
		{ExecutionJournalFilter{SourceID: sourceA.ID}, 1},
		{ExecutionJournalFilter{SourceID: sourceB.ID}, 1},
		{ExecutionJournalFilter{RepositoryID: PrimaryStorageID}, 1},
		{ExecutionJournalFilter{RepositoryID: secondStorage.ID}, 1},
	} {
		if gotPage := journalAll(t, s, ctx, filter.filter); gotPage.Total != filter.want || len(gotPage.Items) != filter.want {
			t.Fatalf("filter %+v returned %+v", filter.filter, gotPage)
		}
	}
	asc := journalAll(t, s, ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID, Sort: "time", Order: "asc"})
	for i := 1; i < len(asc.Items); i++ {
		if asc.Items[i-1].StartedAt.After(*asc.Items[i].StartedAt) {
			t.Fatalf("ascending sort is unstable: %+v", asc.Items)
		}
	}
	desc := journalAll(t, s, ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID, Sort: "time", Order: "desc"})
	for i := 1; i < len(desc.Items); i++ {
		if desc.Items[i-1].StartedAt.Before(*desc.Items[i].StartedAt) {
			t.Fatalf("descending sort is unstable: %+v", desc.Items)
		}
	}
	var paged []string
	for offset := 0; offset < 2; offset++ {
		itemPage, err := s.ExecutionJournal(ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID, Limit: 1, Offset: offset})
		if err != nil || itemPage.Total != 2 || len(itemPage.Items) != 1 {
			t.Fatalf("page offset %d: %+v %v", offset, itemPage, err)
		}
		paged = append(paged, itemPage.Items[0].ID)
	}
	for i := range paged {
		if paged[i] != desc.Items[i].ID {
			t.Fatalf("pagination order differs from stable full order: %v vs %+v", paged, desc.Items)
		}
	}

	if err = s.DeleteJob(ctx, job.ID); err != nil {
		t.Fatalf("completed job deletion must preserve history: %v", err)
	}
	afterDelete := journalAll(t, s, ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID})
	if afterDelete.Total != 2 || len(afterDelete.Items) != 2 {
		t.Fatalf("job deletion lost or duplicated history: %+v", afterDelete)
	}
	for _, item := range afterDelete.Items {
		if item.JobName == "" || item.SourceName == "" || item.RepositoryName == "" {
			t.Fatalf("job deletion erased historical labels: %+v", item)
		}
		if !ids[item.ID] {
			t.Fatalf("job deletion changed journal identity: %+v", item)
		}
	}
	snapsA, err := s.ListSnapshots(ctx, sourceA.ID)
	if err != nil || len(snapsA) != 1 {
		t.Fatalf("job deletion removed snapshots: %+v %v", snapsA, err)
	}
	snapsB, err := s.ListSnapshots(ctx, sourceB.ID)
	if err != nil || len(snapsB) != 1 {
		t.Fatalf("job deletion removed new-source snapshots: %+v %v", snapsB, err)
	}
}

func TestJournalHistorySurvivesSnapshotRotationAndJobDeletion(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	source, job, ids := backupRetentionFixture(t, s, 2)
	oldID, keptID := ids[0], ids[1]
	storages, err := s.ListStorages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	storageName := storages[0].Name
	if _, err = s.SetSnapshotPinned(ctx, keptID, true); err != nil {
		t.Fatal(err)
	}
	restoreCheck, err := s.QueueRestoreCheck(ctx, oldID, "proof.txt")
	if err != nil {
		t.Fatal(err)
	}
	s.executeVerification(ctx, restoreCheck)
	checkDone := waitVerification(t, s, restoreCheck.ID, terminalVerification)
	if checkDone.State != "passed" {
		t.Fatalf("restore check fixture failed: %+v", checkDone)
	}
	restoreDir, err := s.RestoreToNewDirectory(ctx, oldID, []string{"proof.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(restoreDir, "proof.txt")); err != nil || string(data) != "version 1" {
		t.Fatalf("restore fixture: %q %v", data, err)
	}
	if initial := journalAll(t, s, ctx, ExecutionJournalFilter{}); initial.Total == 0 {
		t.Fatal("journal fixture is empty")
	}
	if _, err = s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, KeepLast: 1, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	retention, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.executeRetention(ctx, retention.ID)
	finished, err := s.loadRetentionRun(ctx, s.catalog.DB, retention.ID)
	if err != nil || finished.State != "passed" || finished.DeletedCount != 1 {
		t.Fatalf("rotation fixture failed: %+v %v", finished, err)
	}
	if _, err = s.Snapshot(ctx, oldID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old snapshot should be deleted from catalog: %v", err)
	}
	var verificationCount, restoreRunCount int
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM verification_runs WHERE snapshot_id=?`, oldID).Scan(&verificationCount); err != nil || verificationCount != 1 {
		t.Fatalf("restore check history was deleted with snapshot: %d %v", verificationCount, err)
	}
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM restore_runs WHERE snapshot_id=?`, oldID).Scan(&restoreRunCount); err != nil || restoreRunCount != 1 {
		t.Fatalf("restore history was deleted with snapshot: %d %v", restoreRunCount, err)
	}
	checkRows := journalAll(t, s, ctx, ExecutionJournalFilter{Type: "restore", JobID: job.ID})
	if checkRows.Total != 2 || len(checkRows.Items) != 2 {
		t.Fatalf("restore/check history lost after snapshot rotation: %+v", checkRows)
	}
	foundRestoreCheck := false
	for _, item := range checkRows.Items {
		if item.SnapshotID != oldID || item.JobID != job.ID || item.JobName != job.Name ||
			item.SourceID != source.ID || item.SourceName != source.Name ||
			item.RepositoryID != PrimaryStorageID || item.RepositoryName != storageName {
			t.Fatalf("historical checkpoint labels changed: %+v", item)
		}
		if item.SnapshotAvailable {
			t.Fatalf("deleted snapshot reported as available: %+v", item)
		}
		if item.Kind == "restore" && item.Type == "restore" {
			foundRestoreCheck = true
		}
	}
	if !foundRestoreCheck {
		t.Fatalf("restore check row missing: %+v", checkRows.Items)
	}
	oldBackups := journalAll(t, s, ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID})
	if oldBackups.Total != 2 {
		t.Fatalf("backup history changed after rotation: %+v", oldBackups)
	}
	for _, item := range oldBackups.Items {
		if item.SnapshotID == oldID && item.SnapshotAvailable {
			t.Fatalf("deleted snapshot still available on backup row: %+v", item)
		}
	}
	if rows, err := s.catalog.DB.QueryContext(ctx, "PRAGMA foreign_key_check"); err != nil {
		t.Fatal(err)
	} else if rows.Next() {
		_ = rows.Close()
		t.Fatal("foreign key violation after snapshot rotation")
	} else {
		_ = rows.Close()
	}

	beforeDelete := journalAll(t, s, ctx, ExecutionJournalFilter{})
	if beforeDelete.Total != 6 || len(beforeDelete.Items) != 6 {
		t.Fatalf("unexpected journal fixture before job deletion: %+v", beforeDelete)
	}
	beforeIDs := map[string]bool{}
	for _, item := range beforeDelete.Items {
		beforeIDs[item.Type+":"+item.ID] = true
	}
	if err = s.DeleteJob(ctx, job.ID); err != nil {
		t.Fatalf("job deletion must retain snapshot and history: %v", err)
	}
	afterDelete := journalAll(t, s, ctx, ExecutionJournalFilter{})
	if afterDelete.Total != beforeDelete.Total || len(afterDelete.Items) != len(beforeDelete.Items) {
		t.Fatalf("job deletion lost or duplicated history: before=%d after=%+v", beforeDelete.Total, afterDelete)
	}
	for _, item := range afterDelete.Items {
		if !beforeIDs[item.Type+":"+item.ID] {
			t.Fatalf("job deletion changed journal identities: %+v", item)
		}
		if item.Type == "restore" && (item.JobName != job.Name || item.SourceName != source.Name || item.RepositoryName != storageName) {
			t.Fatalf("job deletion changed historical labels: %+v", item)
		}
		if item.Type == "retention" && (item.JobName != job.Name || item.SourceName != source.Name || item.RepositoryName != storageName) {
			t.Fatalf("retention history lost labels after job deletion: %+v", item)
		}
	}
	remaining, err := s.ListSnapshots(ctx, source.ID)
	if err != nil || len(remaining) != 1 || remaining[0].ID != keptID || !remaining[0].Pinned {
		t.Fatalf("job deletion broke snapshot catalog/protection: %+v %v", remaining, err)
	}
	dest, err := s.RestoreToNewDirectory(ctx, keptID, []string{"proof.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dest, "proof.txt")); err != nil || string(data) != "version 2" {
		t.Fatalf("restore after job deletion: %q %v", data, err)
	}
}

func TestJournalFailedAttemptRemainsErrorAndWaitingRetryIsSeparate(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	root := privateDir(t)
	proof := filepath.Join(root, "proof.txt")
	if err := os.WriteFile(proof, []byte("retry proof"), 0600); err != nil {
		t.Fatal(err)
	}
	source, err := s.Create(ctx, CreateSource{Name: "Retry source", Kind: "local", Path: root})
	if err != nil {
		t.Fatal(err)
	}
	job, err := s.CreateJob(ctx, CreateBackupJob{
		Name: "Retry job", SourceID: source.ID, RepositoryID: PrimaryStorageID,
		RetryCount: intPointer(1), RetryIntervalMinutes: intPointer(1),
		Schedule: ScheduleProfile{Mode: "interval", IntervalUnit: "minutes", IntervalValue: 5, FirstRun: "2099-01-01T02:00", Timezone: "UTC"},
	})
	if err != nil {
		t.Fatal(err)
	}
	hidden := root + ".hidden"
	if err = os.Rename(root, hidden); err != nil {
		t.Fatal(err)
	}
	if err = s.Manual(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if ran, runErr := s.scheduler.RunDue(ctx); !ran || runErr == nil {
		t.Fatalf("first attempt should fail on unavailable source: ran=%v err=%v", ran, runErr)
	}
	page := journalAll(t, s, ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID})
	if page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("failed attempt and waiting retry must be separate rows: %+v", page)
	}
	var failed, waiting *ExecutionJournalItem
	for i := range page.Items {
		item := &page.Items[i]
		switch item.State {
		case "failed":
			failed = item
		case "waiting":
			waiting = item
		}
	}
	if failed == nil || waiting == nil || failed.ID == waiting.ID || failed.OperationID == "" || failed.OperationID != waiting.OperationID {
		t.Fatalf("unexpected failed/waiting split: %+v", page.Items)
	}
	if failed.RetryPending || failed.NextAttemptAt != nil || failed.FinishedAt == nil || failed.FailureCode == "" ||
		failed.JobName != "Retry job" || failed.SourceName != "Retry source" {
		t.Fatalf("failed attempt history was rewritten or lacks labels: %+v", failed)
	}
	if !waiting.RetryPending || waiting.NextAttemptAt == nil || waiting.FinishedAt != nil || waiting.SnapshotID != "" {
		t.Fatalf("waiting row lacks next retry time: %+v", waiting)
	}
	if again := journalAll(t, s, ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID}); again.Total != 2 {
		t.Fatalf("repeated journal query duplicated rows: %+v", again)
	}
	if p := journalAll(t, s, ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID, State: "failed"}); p.Total != 1 || p.Items[0].ID != failed.ID {
		t.Fatalf("failed state filter rewrote waiting: %+v", p)
	}
	if p := journalAll(t, s, ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID, State: "waiting"}); p.Total != 1 || p.Items[0].ID != waiting.ID {
		t.Fatalf("waiting state filter missing: %+v", p)
	}
	if err = s.DeleteJob(ctx, job.ID); err == nil {
		t.Fatal("job with waiting retry was deleted")
	}

	if err = os.Rename(hidden, root); err != nil {
		t.Fatal(err)
	}
	if _, err = s.catalog.DB.ExecContext(ctx, `UPDATE backup_operations SET ready_unix=1 WHERE schedule_id=? AND state='waiting'`, job.ID); err != nil {
		t.Fatal(err)
	}
	if ran, runErr := s.scheduler.RunDue(ctx); !ran || runErr != nil {
		t.Fatalf("retry attempt failed: ran=%v err=%v", ran, runErr)
	}
	after := journalAll(t, s, ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID})
	if after.Total != 2 || len(after.Items) != 2 {
		t.Fatalf("successful retry rewrote history: %+v", after)
	}
	var failedAfter, passedAfter *ExecutionJournalItem
	for i := range after.Items {
		item := &after.Items[i]
		if item.ID == failed.ID {
			failedAfter = item
		}
		if item.State == "passed" {
			passedAfter = item
		}
		if item.State == "waiting" {
			t.Fatalf("waiting row remained after retry: %+v", item)
		}
	}
	if failedAfter == nil || failedAfter.State != "failed" || failedAfter.FailureCode == "" || failedAfter.FinishedAt == nil ||
		failedAfter.RetryPending || failedAfter.NextAttemptAt != nil {
		t.Fatalf("failed attempt was rewritten after retry: %+v", failedAfter)
	}
	if passedAfter == nil || passedAfter.SnapshotID == "" || !passedAfter.SnapshotAvailable || passedAfter.OperationID != failed.OperationID {
		t.Fatalf("successful attempt not linked to operation: %+v", passedAfter)
	}
	if p := journalAll(t, s, ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID, State: "waiting"}); p.Total != 0 {
		t.Fatalf("waiting filter still returns rows after success: %+v", p)
	}
	asc := journalAll(t, s, ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID, Sort: "time", Order: "asc"})
	desc := journalAll(t, s, ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID, Sort: "time", Order: "desc"})
	if asc.Items[0].ID != failed.ID || desc.Items[0].ID != passedAfter.ID {
		t.Fatalf("time sorting wrong after retry: asc=%+v desc=%+v", asc.Items, desc.Items)
	}
	for offset := 0; offset < 2; offset++ {
		p, err := s.ExecutionJournal(ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID, Limit: 1, Offset: offset})
		if err != nil || p.Total != 2 || len(p.Items) != 1 || p.Items[0].ID != desc.Items[offset].ID {
			t.Fatalf("pagination wrong at offset %d: %+v %v", offset, p, err)
		}
	}
	if err = s.DeleteJob(ctx, job.ID); err != nil {
		t.Fatalf("completed retry job deletion failed: %v", err)
	}
	if kept := journalAll(t, s, ctx, ExecutionJournalFilter{Type: "backup", JobID: job.ID}); kept.Total != 2 {
		t.Fatalf("deleting retried job lost history: %+v", kept)
	}
}

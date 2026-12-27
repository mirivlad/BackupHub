package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeResticWrapper(t *testing.T, script string) string {
	t.Helper()
	real, err := exec.LookPath("restic")
	if err != nil {
		t.Fatal(err)
	}
	bin := privateDir(t)
	body := strings.ReplaceAll(script, "@RESTIC@", strconvQuote(real))
	if err := os.WriteFile(filepath.Join(bin, "restic"), []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	old := os.Getenv("PATH")
	t.Cleanup(func() { _ = os.Setenv("PATH", old) })
	if err := os.Setenv("PATH", bin+string(os.PathListSeparator)+old); err != nil {
		t.Fatal(err)
	}
	return bin
}

func leaveStaleLock(t *testing.T, ctx context.Context, repo *repository) {
	t.Helper()
	holder := repo.command(ctx, nil, "check", "--read-data", "--limit-download", "256")
	ready := observeCheckLock(t, holder)
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	waitCheckReady(t, ready)
	waitForResticLock(t, repo)
	if err := holder.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = holder.Wait()
	waitForResticLock(t, repo)
}

func TestAutomaticPruneAfterRetentionRetriesDurablyAcrossRestart(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	source, job, ids := backupRetentionFixture(t, s, 3)
	if _, err := s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, KeepLast: 1, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(privateDir(t), "prune-failed")
	wrapper := fmt.Sprintf(`#!/bin/sh
is_prune=0
for arg in "$@"; do [ "$arg" = prune ] && is_prune=1; done
if [ "$is_prune" = 1 ] && [ ! -f %s ]; then
  : > %s
  echo 'injected prune failure' >&2
  exit 1
fi
exec @RESTIC@ "$@"
`, strconvQuote(marker), strconvQuote(marker))
	writeResticWrapper(t, wrapper)
	queued, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	if err = s.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	runs := waitRetentionRuns(t, s, job.ID, func(runs []RetentionRun) bool {
		return len(runs) == 1 && runs[0].ID == queued.ID && runs[0].State == "passed"
	})
	if runs[0].DeletedCount != 2 || runs[0].NotDeleted != 0 || runs[0].PruneRunID == "" {
		t.Fatalf("unexpected retention result: %+v", runs[0])
	}
	failed := waitPruneRuns(t, s, PrimaryStorageID, func(prunes []PruneRun) bool {
		return len(prunes) == 1 && prunes[0].State == "failed" && prunes[0].RetryPending
	})[0]
	if failed.Origin != "retention" || failed.Attempts != 1 || failed.NextAttemptAt == nil ||
		failed.RetentionRunID != queued.ID || failed.ReportedBlobs != nil || failed.ReportedSize != nil {
		t.Fatalf("failed automatic prune lost durable intent: %+v", failed)
	}
	// The journal reflects the failed attempt and its pending retry, with no
	// meaningless extra rows for the retry.
	page, err := s.ExecutionJournal(ctx, ExecutionJournalFilter{Type: "prune"})
	if err != nil || page.Total != 1 || page.Items[0].State != "failed" || !page.Items[0].RetryPending ||
		page.Items[0].FailureReason == "" {
		t.Fatalf("journal did not expose failed pending prune: %+v %v", page, err)
	}
	cancel()
	s.WaitStopped()
	if remaining, err := s.ListSnapshots(ctx, source.ID); err != nil || len(remaining) != 1 || remaining[0].ID != ids[2] {
		t.Fatalf("retention deletions changed while prune failed: %+v %v", remaining, err)
	}

	// A new service instance resumes the pending maintenance without any new
	// snapshot deletion and without creating another prune row.
	if _, err = s.catalog.DB.ExecContext(ctx, `UPDATE prune_runs SET next_attempt_at=1 WHERE id=?`, failed.ID); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(ctx, s.catalog, s.vault, "", "")
	if err != nil {
		t.Fatal(err)
	}
	restartCtx, restartCancel := context.WithCancel(context.Background())
	if err = restarted.Start(restartCtx); err != nil {
		t.Fatal(err)
	}
	defer func() { restartCancel(); restarted.WaitStopped() }()
	passed := waitPruneRuns(t, restarted, PrimaryStorageID, func(prunes []PruneRun) bool {
		return len(prunes) == 1 && prunes[0].State == "passed"
	})[0]
	if passed.ID != failed.ID || passed.Attempts != 2 || passed.Origin != "retention" || passed.ReportedBlobs == nil || passed.ReportedSize == nil {
		t.Fatalf("pending prune was not completed after restart: %+v", passed)
	}
	var retentionCount int
	if err = restarted.catalog.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM retention_runs`).Scan(&retentionCount); err != nil || retentionCount != 1 {
		t.Fatalf("restart prune created or lost retention runs: %d %v", retentionCount, err)
	}
	if err = restarted.repo.check(ctx, true); err != nil {
		t.Fatalf("repository check after automatic prune: %v", err)
	}
	dest, err := restarted.RestoreToNewDirectory(ctx, ids[2], []string{"proof.txt"})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dest, "proof.txt"))
	if err != nil || string(data) != "version 3" {
		t.Fatalf("restore after automatic prune: %q %v", data, err)
	}
}

func TestAutomaticPruneWaitsForUnfinishedDeletionChain(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	source, job, ids := backupRetentionFixture(t, s, 3)
	if _, err := s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, KeepLast: 1, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	counter := filepath.Join(privateDir(t), "forget-count")
	wrapper := fmt.Sprintf(`#!/bin/sh
is_forget=0
for arg in "$@"; do [ "$arg" = forget ] && is_forget=1; done
if [ "$is_forget" = 1 ]; then
  n=0
  [ -f %s ] && n=$(cat %s)
  n=$((n+1))
  echo "$n" > %s
  if [ "$n" -eq 4 ]; then
    echo 'injected fourth forget failure' >&2
    exit 1
  fi
fi
exec @RESTIC@ "$@"
`, strconvQuote(counter), strconvQuote(counter), strconvQuote(counter))
	writeResticWrapper(t, wrapper)
	oldPath := os.Getenv("PATH")
	first, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.executeRetention(ctx, first.ID)
	failed, err := s.loadRetentionRun(ctx, s.catalog.DB, first.ID)
	if err != nil || failed.State != "failed" || failed.DeletedCount != 1 || failed.NotDeleted != 1 || len(failed.Items) != 2 {
		t.Fatalf("expected partial retention failure: %+v %v", failed, err)
	}
	partialState := map[string]string{}
	for _, item := range failed.Items {
		partialState[item.SnapshotID] = item.State
	}
	hasMarkerRemoved := false
	for _, state := range partialState {
		if state == "marker_removed" {
			hasMarkerRemoved = true
		}
	}
	if !hasMarkerRemoved {
		t.Fatalf("partial deletion state was not preserved: %+v", failed.Items)
	}
	if failed.PruneRunID == "" {
		t.Fatalf("partial success did not persist pending cleanup: %+v", failed)
	}
	pending, err := s.pruneRuns(ctx, `id=?`, 10, failed.PruneRunID)
	if err != nil || len(pending) != 1 || pending[0].State != "queued" || pending[0].Origin != "retention" {
		t.Fatalf("pending cleanup not queued conservatively: %+v %v", pending, err)
	}
	// Restore the real executable and complete the already-started deletion.
	if idx := strings.Index(oldPath, ":"); idx >= 0 {
		if err = os.Setenv("PATH", oldPath[idx+1:]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: false, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	second, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	if err = s.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); s.WaitStopped() }()
	waitRetentionRuns(t, s, job.ID, func(runs []RetentionRun) bool {
		for _, run := range runs {
			if run.ID == second.ID && run.State == "passed" {
				return true
			}
		}
		return false
	})
	prunes := waitPruneRuns(t, s, PrimaryStorageID, func(prunes []PruneRun) bool {
		return len(prunes) == 1 && prunes[0].State == "passed"
	})
	if prunes[0].ID != failed.PruneRunID || prunes[0].Origin != "retention" {
		t.Fatalf("cleanup was duplicated or lost after chain completion: %+v", prunes)
	}
	if linked, err := s.loadRetentionRun(ctx, s.catalog.DB, second.ID); err != nil || linked.PruneRunID != prunes[0].ID {
		t.Fatalf("second retention run is not linked to shared prune: %+v %v", linked, err)
	}
	remaining, err := s.ListSnapshots(ctx, source.ID)
	if err != nil || len(remaining) != 1 || remaining[0].ID != ids[2] {
		t.Fatalf("unexpected remaining snapshots: %+v %v", remaining, err)
	}
	if err = s.repo.check(ctx, true); err != nil {
		t.Fatalf("repository check after chain completion: %v", err)
	}
}

func TestExecutionJournalUnifiedFiltersSortingAndPagination(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	source, job, ids := backupRetentionFixture(t, s, 3)
	start := time.Now().UTC().Add(-time.Minute)
	if _, err := s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, KeepLast: 1, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	queued, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); s.WaitStopped() }()
	waitRetentionRuns(t, s, job.ID, func(runs []RetentionRun) bool {
		return len(runs) == 1 && runs[0].ID == queued.ID && runs[0].State == "passed"
	})
	prunes := waitPruneRuns(t, s, PrimaryStorageID, func(prunes []PruneRun) bool {
		return len(prunes) == 1 && prunes[0].State == "passed"
	})
	check, err := s.QueueRepositoryCheck(ctx, PrimaryStorageID, "metadata")
	if err != nil {
		t.Fatal(err)
	}
	if done := waitVerification(t, s, check.ID, terminalVerification); done.State != "passed" {
		t.Fatalf("repository check failed: %+v", done)
	}
	restoreCheck, err := s.QueueRestoreCheck(ctx, ids[2], "proof.txt")
	if err != nil {
		t.Fatal(err)
	}
	if done := waitVerification(t, s, restoreCheck.ID, terminalVerification); done.State != "passed" || done.Trigger != "manual" {
		t.Fatalf("restore check failed: %+v", done)
	}
	if release, ok := s.tryRepositoryWork(PrimaryStorageID); ok {
		if _, busyErr := s.RestoreToNewDirectory(ctx, ids[2], []string{"proof.txt"}); !errors.Is(busyErr, ErrSnapshotBusy) {
			release()
			t.Fatalf("restore raced with occupied repository: %v", busyErr)
		}
		release()
	}
	dest, err := s.RestoreToNewDirectory(ctx, ids[2], []string{"proof.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dest, "proof.txt")); err != nil || string(data) != "version 3" {
		t.Fatalf("unexpected restored data: %q %v", data, err)
	}

	all, err := s.ExecutionJournal(ctx, ExecutionJournalFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if all.Total != 8 || len(all.Items) != 8 {
		t.Fatalf("unified journal lost operation types: total=%d items=%+v", all.Total, all.Items)
	}
	counts := map[string]int{}
	states := map[string]int{}
	retentionItems := map[string]bool{}
	for _, item := range all.Items {
		counts[item.Type]++
		states[item.State]++
		if item.Type == "retention" {
			if item.ID != queued.ID || item.PlannedDelete != 2 || item.DeletedCount != 2 || item.NotDeleted != 0 ||
				item.PruneRunID != prunes[0].ID || item.PruneState != "passed" || item.PruneReportedBlobs == nil || item.PruneReportedSize == nil {
				t.Fatalf("retention journal summary is wrong: %+v", item)
			}
			for _, exact := range item.Items {
				if exact.State == "done" {
					retentionItems[exact.SnapshotID] = true
				}
			}
		}
		if item.Type == "prune" {
			if item.ID != prunes[0].ID || item.Origin != "retention" || item.RetentionRunID != queued.ID ||
				item.RetentionJobID != job.ID || item.ReportedBlobs == nil || item.ReportedSize == nil || *item.ReportedBlobs != *prunes[0].ReportedBlobs || *item.ReportedSize != *prunes[0].ReportedSize {
				t.Fatalf("prune journal summary is wrong: %+v", item)
			}
		}
		if item.Type == "check" && (item.Kind != "metadata" || item.ID != check.ID) {
			t.Fatalf("repository check journal is wrong: %+v", item)
		}
		if item.Type == "restore" && item.Kind != "restore" && item.Kind != "restore_directory" {
			t.Fatalf("restore journal kind is wrong: %+v", item)
		}
	}
	if counts["backup"] != 3 || counts["retention"] != 1 || counts["prune"] != 1 || counts["check"] != 1 || counts["restore"] != 2 {
		t.Fatalf("journal operation counts are wrong: %+v", counts)
	}
	if states["passed"] != 8 {
		t.Fatalf("expected successful operations in journal: %+v", states)
	}
	if !retentionItems[ids[0]] || !retentionItems[ids[1]] || retentionItems[ids[2]] || len(retentionItems) != 2 {
		t.Fatalf("retention journal lost exact deleted snapshots: %+v", retentionItems)
	}

	checkFilter := func(filter ExecutionJournalFilter, want int) ExecutionJournalPage {
		t.Helper()
		filter.Limit = 100
		page, err := s.ExecutionJournal(ctx, filter)
		if err != nil || page.Total != want || len(page.Items) != want {
			t.Fatalf("filter %+v: total=%d len=%d want=%d err=%v", filter, page.Total, len(page.Items), want, err)
		}
		return page
	}
	checkFilter(ExecutionJournalFilter{Type: "retention"}, 1)
	checkFilter(ExecutionJournalFilter{Type: "check"}, 1)
	checkFilter(ExecutionJournalFilter{State: "passed"}, 8)
	checkFilter(ExecutionJournalFilter{JobID: job.ID}, 5)
	checkFilter(ExecutionJournalFilter{SourceID: source.ID}, 7)
	checkFilter(ExecutionJournalFilter{RepositoryID: PrimaryStorageID}, 8)
	checkFilter(ExecutionJournalFilter{From: start.Format(time.RFC3339Nano)}, 8)
	checkFilter(ExecutionJournalFilter{To: start.Format(time.RFC3339Nano)}, 0)
	checkFilter(ExecutionJournalFilter{State: "failed"}, 0)

	asc, err := s.ExecutionJournal(ctx, ExecutionJournalFilter{Sort: "time", Order: "asc", Limit: 100})
	if err != nil || asc.Total != 8 {
		t.Fatal(err)
	}
	for i := 1; i < len(asc.Items); i++ {
		prev := asc.Items[i-1].StartedAt
		next := asc.Items[i].StartedAt
		if prev == nil || next == nil || prev.After(*next) {
			t.Fatalf("time ascending order is not stable: %+v", asc.Items)
		}
	}
	desc, err := s.ExecutionJournal(ctx, ExecutionJournalFilter{Sort: "time", Order: "desc", Limit: 100})
	if err != nil || len(desc.Items) != 8 {
		t.Fatal(err)
	}
	for i := 1; i < len(desc.Items); i++ {
		prev := desc.Items[i-1].StartedAt
		next := desc.Items[i].StartedAt
		if prev == nil || next == nil || prev.Before(*next) {
			t.Fatalf("time descending order is not stable: %+v", desc.Items)
		}
	}
	byDuration, err := s.ExecutionJournal(ctx, ExecutionJournalFilter{Sort: "duration", Order: "desc", Limit: 100})
	if err != nil || len(byDuration.Items) != 8 {
		t.Fatal(err)
	}
	for i := 1; i < len(byDuration.Items); i++ {
		prev, next := byDuration.Items[i-1].DurationMS, byDuration.Items[i].DurationMS
		if prev == nil || next == nil || *prev < *next {
			t.Fatalf("duration sorting is wrong: %+v", byDuration.Items)
		}
	}
	byType, err := s.ExecutionJournal(ctx, ExecutionJournalFilter{Sort: "type", Order: "asc", Limit: 100})
	if err != nil || len(byType.Items) != 8 {
		t.Fatal(err)
	}
	types := make([]string, len(byType.Items))
	for i, item := range byType.Items {
		types[i] = item.Type
	}
	if !sort.StringsAreSorted(types) {
		t.Fatalf("type sorting is wrong: %v", types)
	}

	var paged []string
	for offset := 0; offset < 8; offset += 3 {
		page, err := s.ExecutionJournal(ctx, ExecutionJournalFilter{Limit: 3, Offset: offset})
		if err != nil || page.Total != 8 || page.Limit != 3 || page.Offset != offset || len(page.Items) == 0 {
			t.Fatalf("page offset=%d: %+v %v", offset, page, err)
		}
		for _, item := range page.Items {
			paged = append(paged, item.Type+":"+item.ID)
		}
	}
	if len(paged) != 8 || len(desc.Items) != 8 {
		t.Fatalf("pagination returned wrong count: %d", len(paged))
	}
	for i, item := range desc.Items {
		if paged[i] != item.Type+":"+item.ID {
			t.Fatalf("paged order differs from stable full order at %d: %s != %s:%s", i, paged[i], item.Type, item.ID)
		}
	}
	for _, invalid := range []ExecutionJournalFilter{
		{Limit: 1000}, {Offset: -1}, {Type: "unknown"}, {State: "unknown"}, {Sort: "unknown"},
		{Order: "sideways"}, {From: "bad-date"}, {JobID: "../bad"},
	} {
		if _, err := s.ExecutionJournal(ctx, invalid); err == nil {
			t.Fatalf("invalid journal filter accepted: %+v", invalid)
		}
	}
}

func TestStaleAndActiveResticLocksAcrossRetentionPruneAndRepositories(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	source, job, ids := backupRetentionFixture(t, s, 2)
	seedLockFixture(t, ctx, s.repo)
	if _, err := s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, KeepLast: 1, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	// A second repository remains usable while primary is locked by a live
	// external Restic process.
	secondStorage, err := s.RegisterStorage(ctx, "Second lock-isolated storage", filepath.Join(privateDir(t), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	secondDir := privateDir(t)
	if err = os.WriteFile(filepath.Join(secondDir, "second.txt"), []byte("second repository"), 0600); err != nil {
		t.Fatal(err)
	}
	secondSource, err := s.Create(ctx, CreateSource{Name: "Second lock source", Kind: "local", Path: secondDir})
	if err != nil {
		t.Fatal(err)
	}
	secondJob := createTestBackupJob(t, s, ctx, secondSource, secondStorage.ID)
	holder := s.repo.command(ctx, nil, "check", "--read-data", "--limit-download", "256")
	ready := observeCheckLock(t, holder)
	if err = holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if holder.ProcessState == nil {
			_ = holder.Process.Kill()
			_ = holder.Wait()
		}
	}()
	waitCheckReady(t, ready)
	waitForResticLock(t, s.repo)
	if err = holder.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	if err = s.Manual(ctx, secondJob.ID); err != nil {
		t.Fatal(err)
	}
	if ran, err := s.scheduler.RunDue(ctx); !ran || err != nil {
		t.Fatalf("active lock on primary blocked isolated repository: ran=%v err=%v", ran, err)
	}
	if snaps, err := s.ListSnapshots(ctx, secondSource.ID); err != nil || len(snaps) != 1 {
		t.Fatalf("isolated repository backup missing: %+v %v", snaps, err)
	}

	// Retention queues with clear waiting state while the live lock exists.
	queued, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.executeRetention(ctx, queued.ID)
	waiting, err := s.loadRetentionRun(ctx, s.catalog.DB, queued.ID)
	if err != nil || waiting.State != "queued" || waiting.Attempts != 1 || waiting.NextAttemptAt == nil ||
		!strings.Contains(waiting.Detail, "заблокирован") {
		t.Fatalf("retention did not queue a clear waiting retry: %+v %v", waiting, err)
	}
	if err = holder.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("live lock holder was touched: %v", err)
	}
	waitForResticLock(t, s.repo)

	// Kill the holder: its lock becomes stale, and the retained run resumes
	// automatically after the configured retry interval.
	if err = holder.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = holder.Wait()
	waitForResticLock(t, s.repo)
	if _, err = s.catalog.DB.ExecContext(ctx, `UPDATE retention_runs SET next_attempt_at=1 WHERE id=?`, queued.ID); err != nil {
		t.Fatal(err)
	}
	s.executeRetention(ctx, queued.ID)
	completed, err := s.loadRetentionRun(ctx, s.catalog.DB, queued.ID)
	if err != nil || completed.State != "passed" || completed.DeletedCount != 1 ||
		!strings.Contains(completed.Notes, "Автоматически снята устаревшая блокировка Restic") {
		t.Fatalf("retention did not recover after safe stale unlock: %+v %v", completed, err)
	}
	if completed.PruneRunID == "" {
		t.Fatalf("completed retention did not schedule automatic prune: %+v", completed)
	}
	// The automatic prune itself also handles a stale lock and records it.
	leaveStaleLock(t, ctx, s.repo)
	s.executePrune(ctx, completed.PruneRunID)
	prunes, err := s.pruneRuns(ctx, `id=?`, 5, completed.PruneRunID)
	if err != nil || len(prunes) != 1 || prunes[0].State != "passed" || prunes[0].ReportedBlobs == nil || prunes[0].ReportedSize == nil ||
		!strings.Contains(prunes[0].Notes, "Автоматически снята устаревшая блокировка Restic") {
		t.Fatalf("prune did not recover after safe stale unlock: %+v %v", prunes, err)
	}
	remaining, err := s.ListSnapshots(ctx, source.ID)
	if err != nil || len(remaining) != 1 || remaining[0].ID != ids[1] {
		t.Fatalf("wrong remaining snapshots: %+v %v", remaining, err)
	}
	if err = s.repo.check(ctx, true); err != nil {
		t.Fatalf("repository invalid after automatic unlock/cleanup: %v", err)
	}
}

func TestJournalStateMappingAndServerPaginationErrors(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic unavailable")
	}
	s := serviceFixture(t)
	ctx := context.Background()
	// A queued prune with pending retry is exposed as a retryable error, not a
	// duplicate journal operation, and queued checks map to waiting.
	runID, err := randomID()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().UnixMilli()
	if _, err = s.catalog.DB.ExecContext(ctx, `INSERT INTO prune_runs(id,repository_id,trigger,origin,state,created_at,finished_at,attempts,retry_pending,next_attempt_at,detail)
		VALUES(?, 'primary','manual','retention','failed',?,?,1,1,?,?)`, runID, now, now, now+1000, "Restic prune не выполнен: тестовая ошибка."); err != nil {
		t.Fatal(err)
	}
	page, err := s.ExecutionJournal(ctx, ExecutionJournalFilter{Type: "prune", Limit: 10})
	if err != nil || page.Total != 1 || page.Items[0].State != "failed" || !page.Items[0].RetryPending ||
		page.Items[0].Origin != "retention" || page.Items[0].FailureReason == "" {
		t.Fatalf("unexpected retryable prune journal: %+v %v", page, err)
	}
	sourceRoot := privateDir(t)
	if err := os.WriteFile(filepath.Join(sourceRoot, "proof.txt"), []byte("journal partial"), 0600); err != nil {
		t.Fatal(err)
	}
	source, err := s.Create(ctx, CreateSource{Name: "Journal partial source", Kind: "local", Path: sourceRoot})
	if err != nil {
		t.Fatal(err)
	}
	job := createTestBackupJob(t, s, ctx, source, PrimaryStorageID)
	partialID, err := randomID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.catalog.DB.ExecContext(ctx, `INSERT INTO retention_runs(id,job_id,repository_id,source_id,trigger,state,policy_json,created_at,started_at,finished_at,planned_delete,deleted_count,detail)
		VALUES(?,?,? ,?,'scheduled','passed','{}',?,?,?,2,1,'Удалено снимков: 1 из запланированных 2 (не удалено: 1).')`,
		partialID, job.ID, PrimaryStorageID, source.ID, now, now, now+500); err != nil {
		t.Fatal(err)
	}
	if _, err = s.catalog.DB.ExecContext(ctx, `INSERT INTO retention_items(run_id,snapshot_id,restic_id,marker_id,source_id,committed_at,state,detail,updated_at)
		VALUES(?, 'partial-kept','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',?,'2026-12-27T00:00:00Z','skipped','Политика изменена',?)`,
		partialID, source.ID, now); err != nil {
		t.Fatal(err)
	}
	partial, err := s.ExecutionJournal(ctx, ExecutionJournalFilter{Type: "retention", State: "partial", JobID: job.ID})
	if err != nil || partial.Total != 1 || partial.Items[0].ID != partialID || partial.Items[0].NotDeleted != 1 ||
		partial.Items[0].SkippedCount != 1 || partial.Items[0].Trigger != "scheduled" {
		t.Fatalf("partial retention was not mapped in journal: %+v %v", partial, err)
	}
	if _, err := s.ExecutionJournal(ctx, ExecutionJournalFilter{Limit: 1, Offset: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExecutionJournal(ctx, ExecutionJournalFilter{Limit: -1}); err == nil {
		t.Fatal("negative journal limit accepted")
	}
}

func TestPasswordlessAutomaticPruneAndStaleLock(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	if err := s.SetDefaultRepositoryPasswordMode(ctx, NoPasswordMode); err != nil {
		t.Fatal(err)
	}
	storage, err := s.registerStorage(ctx, "Passwordless maintenance", filepath.Join(privateDir(t), "repo"), "", NoPasswordMode)
	if err != nil || storage.PasswordMode != NoPasswordMode {
		t.Fatalf("passwordless storage registration: %+v %v", storage, err)
	}
	sourceDir := privateDir(t)
	proof := filepath.Join(sourceDir, "proof.txt")
	if err = os.WriteFile(proof, []byte("version 1"), 0600); err != nil {
		t.Fatal(err)
	}
	source, err := s.Create(ctx, CreateSource{Name: "Passwordless maintenance source", Kind: "local", Path: sourceDir})
	if err != nil {
		t.Fatal(err)
	}
	job := createTestBackupJob(t, s, ctx, source, storage.ID)
	runBackup(t, s, job.ID)
	if err = os.WriteFile(proof, []byte("version 2"), 0600); err != nil {
		t.Fatal(err)
	}
	runBackup(t, s, job.ID)
	snaps, err := s.ListSnapshots(ctx, source.ID)
	if err != nil || len(snaps) != 2 {
		t.Fatalf("passwordless snapshots missing: %+v %v", snaps, err)
	}
	keptID := snaps[0].ID
	if _, err = s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, KeepLast: 1, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	repo, err := s.repositoryFor(ctx, storage.ID)
	if err != nil {
		t.Fatal(err)
	}
	seedLockFixture(t, ctx, repo)
	leaveStaleLock(t, ctx, repo)
	queued, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.executeRetention(ctx, queued.ID)
	done, err := s.loadRetentionRun(ctx, s.catalog.DB, queued.ID)
	if err != nil || done.State != "passed" || done.DeletedCount != 1 || done.PruneRunID == "" ||
		!strings.Contains(done.Notes, "Автоматически снята устаревшая блокировка Restic") {
		t.Fatalf("passwordless retention did not safely unlock and schedule prune: %+v %v", done, err)
	}
	leaveStaleLock(t, ctx, repo)
	s.executePrune(ctx, done.PruneRunID)
	prunes, err := s.pruneRuns(ctx, `id=?`, 5, done.PruneRunID)
	if err != nil || len(prunes) != 1 || prunes[0].State != "passed" || prunes[0].ReportedBlobs == nil || prunes[0].ReportedSize == nil ||
		!strings.Contains(prunes[0].Notes, "Автоматически снята устаревшая блокировка Restic") {
		t.Fatalf("passwordless automatic prune did not safely unlock: %+v %v", prunes, err)
	}
	remaining, err := s.ListSnapshots(ctx, source.ID)
	if err != nil || len(remaining) != 1 || remaining[0].ID != keptID {
		t.Fatalf("passwordless retention left wrong snapshots: %+v %v", remaining, err)
	}
	dest, err := s.RestoreToNewDirectory(ctx, keptID, []string{"proof.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dest, "proof.txt")); err != nil || string(data) != "version 2" {
		t.Fatalf("passwordless restore after prune: %q %v", data, err)
	}
	if err = repo.check(ctx, true); err != nil {
		t.Fatalf("passwordless repository check after maintenance: %v", err)
	}
}

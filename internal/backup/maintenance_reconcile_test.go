package backup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func insertDurableRetention(t *testing.T, s *Service, id, jobID, sourceID, state string, items []struct {
	snapshotID, state string
	updatedAt         int64
}) {
	t.Helper()
	now := time.Now().UTC().UnixMilli()
	if _, err := s.catalog.DB.ExecContext(context.Background(), `INSERT INTO retention_runs
		(id,job_id,repository_id,source_id,trigger,state,policy_json,created_at,started_at,finished_at,planned_delete,deleted_count,detail)
		VALUES(?,?,?,?, 'manual', ?, '{}', ?, ?, ?, ?, 1, 'durable test state')`,
		id, jobID, PrimaryStorageID, sourceID, state, now-1000, now-900, now-800, len(items)); err != nil {
		t.Fatal(err)
	}
	for index, item := range items {
		resticID := fmt.Sprintf("%064x", index+1)
		markerID := fmt.Sprintf("%064x", index+101)
		if _, err := s.catalog.DB.ExecContext(context.Background(), `INSERT INTO retention_items
			(run_id,snapshot_id,restic_id,marker_id,source_id,committed_at,state,detail,updated_at)
			VALUES(?,?,?,?,?,?,?,?,?)`, id, item.snapshotID, resticID, markerID, sourceID, "2026-12-01T00:00:00Z", item.state, "", item.updatedAt); err != nil {
			t.Fatal(err)
		}
	}
}

func TestParseResticPruneReport(t *testing.T) {
	sample := "loading indexes...\ntotal prune:           2 blobs / 1.250 MiB\nremaining: 3 blobs / 4.000 MiB\n"
	blobs, size := parseResticPruneReport([]byte(sample))
	if blobs == nil || size == nil || *blobs != 2 || *size != "1.250 MiB" {
		t.Fatalf("unexpected parsed Restic prune report: %v %v", blobs, size)
	}
	blobs, size = parseResticPruneReport([]byte("total prune:           0 blobs / 0 B\r\n"))
	if blobs == nil || size == nil || *blobs != 0 || *size != "0 B" {
		t.Fatalf("unexpected zero Restic prune report: %v %v", blobs, size)
	}
	for _, invalid := range []string{"", "loading indexes...\nremaining: 2 blobs / 1.000 MiB\n", "total prune: broken\n", "total prune: 2 blobs / huge\n"} {
		if b, z := parseResticPruneReport([]byte(invalid)); b != nil || z != nil {
			t.Fatalf("invalid report %q parsed as %v %v", invalid, b, z)
		}
	}
}

func TestPruneReconciliationRecoversSQLiteErrorAndNeverDuplicates(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	source, job, ids := backupRetentionFixture(t, s, 2)
	if _, err := s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, KeepLast: 1, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.DB.ExecContext(ctx, `CREATE TRIGGER fail_prune_enqueue BEFORE INSERT ON prune_runs
		WHEN NEW.origin='retention' BEGIN SELECT RAISE(ABORT,'injected enqueue failure'); END`); err != nil {
		t.Fatal(err)
	}
	queued, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.executeRetention(ctx, queued.ID)
	finished, err := s.loadRetentionRun(ctx, s.catalog.DB, queued.ID)
	if err != nil || finished.State != "passed" || finished.DeletedCount != 1 || finished.PruneRunID != "" {
		t.Fatalf("retention did not preserve deletion result: %+v %v", finished, err)
	}
	if !strings.Contains(finished.Detail, "сверке обслуживания") || strings.Contains(finished.Detail, "вручную") {
		t.Fatalf("transient enqueue error must not require manual prune: %s", finished.Detail)
	}
	var pruneCount int
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM prune_runs`).Scan(&pruneCount); err != nil || pruneCount != 0 {
		t.Fatalf("injected enqueue failure unexpectedly created prune rows: %d %v", pruneCount, err)
	}
	if _, err = s.catalog.DB.ExecContext(ctx, `DROP TRIGGER fail_prune_enqueue`); err != nil {
		t.Fatal(err)
	}

	restarted, err := New(ctx, s.catalog, s.vault, "", "")
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	if err = restarted.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	prunes := waitPruneRuns(t, restarted, PrimaryStorageID, func(runs []PruneRun) bool {
		return len(runs) == 1 && runs[0].State == "passed"
	})
	if prunes[0].Origin != "retention" || prunes[0].RetentionRunID != queued.ID ||
		prunes[0].ReportedBlobs == nil || prunes[0].ReportedSize == nil {
		t.Fatalf("startup reconciliation did not complete linked Restic-reported prune: %+v", prunes[0])
	}
	linked, err := restarted.loadRetentionRun(ctx, s.catalog.DB, queued.ID)
	if err != nil || linked.PruneRunID != prunes[0].ID || linked.PruneState != "passed" ||
		linked.PruneReportedBlobs == nil || linked.PruneReportedSize == nil {
		t.Fatalf("retention was not linked to reconciled prune: %+v %v", linked, err)
	}
	// Repeated reconciliation and a service restart after successful cleanup
	// must not duplicate prune work.
	if err = restarted.reconcilePendingPrunes(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	restarted.WaitStopped()
	again, err := New(ctx, s.catalog, s.vault, "", "")
	if err != nil {
		t.Fatal(err)
	}
	againCtx, againCancel := context.WithCancel(context.Background())
	if err = again.Start(againCtx); err != nil {
		t.Fatal(err)
	}
	defer func() { againCancel(); again.WaitStopped() }()
	if err = again.reconcilePendingPrunes(ctx); err != nil {
		t.Fatal(err)
	}
	if err = again.catalog.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM prune_runs`).Scan(&pruneCount); err != nil || pruneCount != 1 {
		t.Fatalf("successful prune was duplicated after reconcile/restart: %d %v", pruneCount, err)
	}
	remaining, err := again.ListSnapshots(ctx, source.ID)
	if err != nil || len(remaining) != 1 || remaining[0].ID != ids[1] {
		t.Fatalf("unexpected remaining snapshots: %+v %v", remaining, err)
	}
}

func TestPruneReconciliationRecoversCrashBetweenDeletionAndEnqueue(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	source, job, ids := backupRetentionFixture(t, s, 1)
	// Simulate a crash after the durable deletion item was fixed as done but
	// before the retention run finished and auto-prune was enqueued: the run
	// is still running and no prune row exists.
	insertDurableRetention(t, s, "crash-before-enqueue", job.ID, source.ID, "running", []struct {
		snapshotID, state string
		updatedAt         int64
	}{{ids[0], "done", time.Now().UTC().Add(-time.Second).UnixMilli()}})
	restarted, err := New(ctx, s.catalog, s.vault, "", "")
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	if err = restarted.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); restarted.WaitStopped() }()
	prunes := waitPruneRuns(t, restarted, PrimaryStorageID, func(runs []PruneRun) bool {
		return len(runs) == 1 && runs[0].State == "passed"
	})
	if prunes[0].Origin != "retention" || prunes[0].RetentionRunID != "crash-before-enqueue" ||
		prunes[0].ReportedBlobs == nil || prunes[0].ReportedSize == nil {
		t.Fatalf("crash recovery did not restore linked cleanup: %+v", prunes[0])
	}
	retention := waitRetentionRuns(t, restarted, job.ID, func(runs []RetentionRun) bool {
		return len(runs) == 1 && runs[0].ID == "crash-before-enqueue" && runs[0].State == "passed" && runs[0].DeletedCount == 1
	})[0]
	if retention.PruneRunID != prunes[0].ID || retention.PruneState != "passed" {
		t.Fatalf("recovered retention run is not linked to cleanup: %+v", retention)
	}
	if err = restarted.reconcilePendingPrunes(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = restartCountRows(restarted, ctx, &count); err != nil || count != 1 {
		t.Fatalf("crash recovery duplicated prune: %d %v", count, err)
	}
	dest, err := restarted.RestoreToNewDirectory(ctx, ids[0], []string{"proof.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dest, "proof.txt")); err != nil || string(data) != "version 1" {
		t.Fatalf("restore after crash recovery: %q %v", data, err)
	}
}

func restartCountRows(s *Service, ctx context.Context, count *int) error {
	return s.catalog.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM prune_runs`).Scan(count)
}

func TestPruneReconciliationPreservesUpgradeOrigin(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	source, job, ids := backupRetentionFixture(t, s, 1)
	now := time.Now().UTC().UnixMilli()
	insertDurableRetention(t, s, "upgrade-seeded", job.ID, source.ID, "passed", []struct {
		snapshotID, state string
		updatedAt         int64
	}{{ids[0], "done", now}})
	if _, err := s.catalog.DB.ExecContext(ctx, `INSERT INTO prune_runs
		(id,repository_id,trigger,state,created_at,detail,origin,retention_run_id)
		VALUES('upgrade-prune',?,'manual','queued',?, 'Автоматический prune после обновления с 0.8.0','upgrade','upgrade-seeded')`,
		PrimaryStorageID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.catalog.DB.ExecContext(ctx, `UPDATE retention_runs SET prune_run_id='upgrade-prune' WHERE id='upgrade-seeded'`); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(ctx, s.catalog, s.vault, "", "")
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); restarted.WaitStopped() }()
	if err = restarted.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	prunes := waitPruneRuns(t, restarted, PrimaryStorageID, func(runs []PruneRun) bool {
		return len(runs) == 1 && runs[0].ID == "upgrade-prune" && runs[0].State == "passed"
	})
	if prunes[0].Origin != "upgrade" || prunes[0].RetentionRunID != "upgrade-seeded" ||
		prunes[0].ReportedBlobs == nil || prunes[0].ReportedSize == nil {
		t.Fatalf("startup reconciliation rewrote or broke seeded upgrade prune: %+v", prunes[0])
	}
	if err = restarted.reconcilePendingPrunes(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	var origin string
	if err = restarted.catalog.DB.QueryRowContext(ctx, `SELECT COUNT(*),MIN(origin) FROM prune_runs`).Scan(&count, &origin); err != nil || count != 1 || origin != "upgrade" {
		t.Fatalf("upgrade prune was duplicated or re-tagged: count=%d origin=%q %v", count, origin, err)
	}
	linked, err := restarted.loadRetentionRun(ctx, s.catalog.DB, "upgrade-seeded")
	if err != nil || linked.PruneRunID != "upgrade-prune" || linked.PruneOrigin != "upgrade" || linked.PruneState != "passed" {
		t.Fatalf("seeded retention link lost after cleanup: %+v %v", linked, err)
	}
}

func TestPruneReconciliationPeriodicSharedRepositoriesAndPartialDeletions(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	rootA := privateDir(t)
	if err := os.WriteFile(filepath.Join(rootA, "a.txt"), []byte("a"), 0600); err != nil {
		t.Fatal(err)
	}
	sourceA, err := s.Create(ctx, CreateSource{Name: "Shared repo A", Kind: "local", Path: rootA})
	if err != nil {
		t.Fatal(err)
	}
	jobA := createTestBackupJob(t, s, ctx, sourceA, PrimaryStorageID)
	rootB := privateDir(t)
	if err := os.WriteFile(filepath.Join(rootB, "b.txt"), []byte("b"), 0600); err != nil {
		t.Fatal(err)
	}
	sourceB, err := s.Create(ctx, CreateSource{Name: "Shared repo B", Kind: "local", Path: rootB})
	if err != nil {
		t.Fatal(err)
	}
	jobB := createTestBackupJob(t, s, ctx, sourceB, PrimaryStorageID)
	base := time.Now().UTC().Add(-time.Minute).UnixMilli()
	insertDurableRetention(t, s, "reconcile-a", jobA.ID, sourceA.ID, "failed", []struct {
		snapshotID, state string
		updatedAt         int64
	}{{"snap-a-done", "done", base}, {"snap-a-partial", "marker_removed", base + 10}})
	insertDurableRetention(t, s, "reconcile-b", jobB.ID, sourceB.ID, "passed", []struct {
		snapshotID, state string
		updatedAt         int64
	}{{"snap-b-done", "done", base}})

	if err = s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); s.WaitStopped() }()
	// Startup reconciliation must create exactly one queued cleanup for the
	// shared repository, linked to both jobs' unpruned runs, but it must not
	// execute while an unfinished marker_removed item blocks the durable chain.
	var pruneID string
	waitUntil(t, ctx, func() bool {
		var id, state, origin string
		var count int
		if err := s.catalog.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM prune_runs`).Scan(&count); err != nil || count != 1 {
			return false
		}
		if err := s.catalog.DB.QueryRowContext(ctx, `SELECT id,state,origin FROM prune_runs`).Scan(&id, &state, &origin); err != nil {
			return false
		}
		pruneID = id
		return state == "queued" && origin == "retention"
	})
	time.Sleep(150 * time.Millisecond)
	var state string
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT state FROM prune_runs WHERE id=?`, pruneID).Scan(&state); err != nil || state != "queued" {
		t.Fatalf("partial deletion did not block prune: %q %v", state, err)
	}
	var linkedA, linkedB string
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT COALESCE(prune_run_id,'') FROM retention_runs WHERE id='reconcile-a'`).Scan(&linkedA); err != nil || linkedA != pruneID {
		t.Fatalf("partial retention run not linked to shared cleanup: %q %v", linkedA, err)
	}
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT COALESCE(prune_run_id,'') FROM retention_runs WHERE id='reconcile-b'`).Scan(&linkedB); err != nil || linkedB != pruneID {
		t.Fatalf("second job retention run not linked to single repo cleanup: %q %v", linkedB, err)
	}
	// Completing the durable deletion chain releases the pending cleanup once.
	if _, err = s.catalog.DB.ExecContext(ctx, `UPDATE retention_items SET state='done' WHERE run_id='reconcile-a' AND snapshot_id='snap-a-partial'`); err != nil {
		t.Fatal(err)
	}
	s.notifyRetention()
	prunes := waitPruneRuns(t, s, PrimaryStorageID, func(runs []PruneRun) bool {
		return len(runs) == 1 && runs[0].ID == pruneID && runs[0].State == "passed"
	})
	if prunes[0].ReportedBlobs == nil || prunes[0].ReportedSize == nil {
		t.Fatalf("Restic prune report metrics missing: %+v", prunes[0])
	}
	finishedAt := prunes[0].FinishedAt.UnixMilli()

	// A later durable deletion must be discovered by periodic reconciliation
	// even without any new retention run being executed by the test.
	insertDurableRetention(t, s, "reconcile-c", jobA.ID, sourceA.ID, "passed", []struct {
		snapshotID, state string
		updatedAt         int64
	}{{"snap-c-done", "done", finishedAt + 1}})
	waitUntil(t, ctx, func() bool {
		var count int
		return s.catalog.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM prune_runs WHERE state='passed'`).Scan(&count) == nil && count == 2
	})
	waitPruneRuns(t, s, PrimaryStorageID, func(runs []PruneRun) bool {
		return len(runs) == 2 && runs[0].State == "passed"
	})
	if err = s.reconcilePendingPrunes(ctx); err != nil {
		t.Fatal(err)
	}
	var total int
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM prune_runs`).Scan(&total); err != nil || total != 2 {
		t.Fatalf("periodic reconcile duplicated already completed cleanups: %d %v", total, err)
	}
}

func TestPruneSuccessWithoutResticMetricsShowsUnknown(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	writeResticWrapper(t, `#!/bin/sh
is_prune=0
for arg in "$@"; do [ "$arg" = prune ] && is_prune=1; done
if [ "$is_prune" = 1 ]; then
  out="$(mktemp)" || exit 1
  @RESTIC@ "$@" > "$out"
  status=$?
  grep -v '^total prune:' "$out" || true
  rm -f "$out"
  exit $status
fi
exec @RESTIC@ "$@"
`)
	run, err := s.QueueStoragePrune(ctx, PrimaryStorageID)
	if err != nil {
		t.Fatal(err)
	}
	s.executePrune(ctx, run.ID)
	prunes, err := s.pruneRuns(ctx, `id=?`, 5, run.ID)
	if err != nil || len(prunes) != 1 || prunes[0].State != "passed" {
		t.Fatalf("prune without report did not succeed: %+v %v", prunes, err)
	}
	if prunes[0].ReportedBlobs != nil || prunes[0].ReportedSize != nil || !strings.Contains(prunes[0].Detail, "неизвестно") {
		t.Fatalf("missing Restic metrics must be explicitly unknown: %+v", prunes[0])
	}
}

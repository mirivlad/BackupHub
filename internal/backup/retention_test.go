package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mirivlad/BackupHub/internal/catalog"
	"github.com/mirivlad/BackupHub/internal/vault"
)

func backupRetentionFixture(t *testing.T, s *Service, count int) (Source, BackupJob, []string) {
	t.Helper()
	ctx := context.Background()
	root := privateDir(t)
	file := filepath.Join(root, "proof.txt")
	if err := os.WriteFile(file, []byte("version 1"), 0600); err != nil {
		t.Fatal(err)
	}
	source, err := s.Create(ctx, CreateSource{Name: "Retention source", Kind: "local", Path: root})
	if err != nil {
		t.Fatal(err)
	}
	job := createTestBackupJob(t, s, ctx, source, PrimaryStorageID)
	ids := []string{}
	seen := map[string]bool{}
	for i := 0; i < count; i++ {
		if err := os.WriteFile(file, []byte(fmt.Sprintf("version %d", i+1)), 0600); err != nil {
			t.Fatal(err)
		}
		runBackup(t, s, job.ID)
		snaps, err := s.ListSnapshots(ctx, source.ID)
		if err != nil {
			t.Fatal(err)
		}
		var fresh string
		for _, snap := range snaps {
			if !seen[snap.ID] {
				fresh = snap.ID
				seen[snap.ID] = true
				break
			}
		}
		if fresh == "" {
			t.Fatalf("backup %d did not create a new snapshot", i)
		}
		ids = append(ids, fresh)
	}
	return source, job, ids
}

func resticSnapshotSet(t *testing.T, repo *repository) map[string]resticRecoverySnapshot {
	t.Helper()
	raw, err := repo.run(context.Background(), nil, "snapshots", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var list []resticRecoverySnapshot
	if err = json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	out := map[string]resticRecoverySnapshot{}
	for _, snap := range list {
		out[snap.ID] = snap
	}
	return out
}

func waitRetentionRuns(t *testing.T, s *Service, jobID string, check func([]RetentionRun) bool) []RetentionRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	for {
		runs, err := s.retentionRuns(ctx, jobID)
		if err != nil {
			t.Fatal(err)
		}
		if check(runs) {
			return runs
		}
		select {
		case <-ctx.Done():
			t.Fatalf("retention runs did not reach expected state: %+v", runs)
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func waitPruneRuns(t *testing.T, s *Service, repositoryID string, check func([]PruneRun) bool) []PruneRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	for {
		runs, err := s.StoragePruneRuns(ctx, repositoryID)
		if err != nil {
			t.Fatal(err)
		}
		if check(runs) {
			return runs
		}
		select {
		case <-ctx.Done():
			t.Fatalf("prune runs did not reach expected state: %+v", runs)
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func TestRetentionRotationProtectsPinnedSchedulesPruneAndRestores(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	started := false
	defer func() {
		cancel()
		if started {
			s.WaitStopped()
		}
	}()
	source, job, ids := backupRetentionFixture(t, s, 3)

	// Existing installations default to no deletion.
	status, err := s.JobRetentionStatus(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Policy.Enabled || len(status.Preview.Delete) != 0 || len(status.Preview.Keep) != 3 {
		t.Fatalf("default policy must retain all: %+v", status)
	}
	if _, err = s.QueueJobRetention(ctx, job.ID); !errors.Is(err, ErrRetentionDisabled) {
		t.Fatalf("disabled policy could be executed manually: %v", err)
	}
	preview, err := s.PreviewJobRetention(ctx, job.ID, &JobRetention{Enabled: true, KeepLast: 1, Timezone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Delete) != 1 || len(preview.Keep) != 2 || preview.Keep[0].SnapshotID != ids[2] || preview.Keep[1].SnapshotID != ids[1] || preview.Delete[0].SnapshotID != ids[0] {
		t.Fatalf("unexpected exact preview before enable: %+v", preview)
	}
	zeroStatus, err := s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, Timezone: "UTC"})
	if err != nil {
		t.Fatalf("explicit all-zero policy rejected: %v", err)
	}
	if len(zeroStatus.Preview.Keep) != 1 || zeroStatus.Preview.Keep[0].SnapshotID != ids[2] || len(zeroStatus.Preview.Delete) != 2 {
		t.Fatalf("unexpected all-zero preview: %+v", zeroStatus.Preview)
	}
	release, locked := s.tryRepositoryWork(PrimaryStorageID)
	if !locked {
		t.Fatal("could not reserve repository for pin conflict test")
	}
	if _, err = s.SetSnapshotPinned(ctx, ids[1], true); !errors.Is(err, ErrSnapshotBusy) {
		release()
		t.Fatalf("pin succeeded while repository work was active: %v", err)
	}
	release()
	if pinned, err := s.SetSnapshotPinned(ctx, ids[1], true); err != nil || !pinned.Pinned {
		t.Fatalf("pin failed: %+v %v", pinned, err)
	}
	status, err = s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, KeepLast: 1, Timezone: "UTC", ScheduleIntervalHours: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Preview.Delete) != 1 {
		t.Fatalf("pinned snapshot not protected in saved preview: %+v", status.Preview)
	}
	for _, item := range status.Preview.Delete {
		if item.SnapshotID == ids[1] {
			t.Fatalf("pinned snapshot scheduled for deletion: %+v", status.Preview)
		}
	}

	// Capture Restic IDs before deletion to verify both native and marker removal.
	expectedRestic := map[string][2]string{}
	for _, id := range ids {
		var resticID, markerID string
		if err = s.catalog.DB.QueryRowContext(ctx, `SELECT f.restic_id,sp.manifest_ref FROM file_snapshots f JOIN snapshots sp ON sp.id=f.snapshot_id WHERE f.snapshot_id=?`, id).Scan(&resticID, &markerID); err != nil {
			t.Fatal(err)
		}
		expectedRestic[id] = [2]string{resticID, markerID}
	}
	run, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Trigger != "manual" || run.PlannedDelete != 1 {
		t.Fatalf("unexpected queued run: %+v", run)
	}
	if err = s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	started = true
	runs := waitRetentionRuns(t, s, job.ID, func(runs []RetentionRun) bool { return len(runs) == 1 && runs[0].State == "passed" })
	if runs[0].ID != run.ID || runs[0].DeletedCount != 1 || runs[0].NotDeleted != 0 || !strings.Contains(runs[0].Detail, "Удалено снимков: 1") {
		t.Fatalf("unexpected completed retention run: %+v", runs[0])
	}
	autoPrunes := waitPruneRuns(t, s, PrimaryStorageID, func(runs []PruneRun) bool {
		return len(runs) == 1 && runs[0].State == "passed"
	})
	if autoPrunes[0].Origin != "retention" || autoPrunes[0].RetentionRunID != run.ID || autoPrunes[0].ReportedBlobs == nil || autoPrunes[0].ReportedSize == nil {
		t.Fatalf("automatic prune after retention was not linked or measured: %+v", autoPrunes[0])
	}
	linked, err := s.loadRetentionRun(ctx, s.catalog.DB, run.ID)
	if err != nil || linked.PruneRunID != autoPrunes[0].ID || linked.PruneState != "passed" || linked.PruneReportedBlobs == nil || linked.PruneReportedSize == nil {
		t.Fatalf("retention run does not expose linked prune result: %+v %v", linked, err)
	}
	remaining, err := s.ListSnapshots(ctx, source.ID)
	if err != nil || len(remaining) != 2 {
		t.Fatalf("wrong remaining catalog snapshots: %+v %v", remaining, err)
	}
	present := map[string]bool{}
	for _, snap := range remaining {
		present[snap.ID] = true
	}
	if !present[ids[1]] || !present[ids[2]] {
		t.Fatalf("protected snapshots missing: %+v", remaining)
	}
	resticSnaps := resticSnapshotSet(t, s.repo)
	for _, deleted := range []string{ids[0]} {
		for _, resticID := range expectedRestic[deleted] {
			if _, exists := resticSnaps[resticID]; exists {
				t.Fatalf("Restic snapshot %s was not forgotten", resticID)
			}
		}
	}
	for _, kept := range []string{ids[1], ids[2]} {
		for _, resticID := range expectedRestic[kept] {
			if _, exists := resticSnaps[resticID]; !exists {
				t.Fatalf("protected Restic snapshot %s was removed", resticID)
			}
		}
	}
	// Remaining copies restore independently, including the pinned older one.
	for id, want := range map[string]string{ids[1]: "version 2", ids[2]: "version 3"} {
		dest, err := s.RestoreToNewDirectory(ctx, id, []string{"proof.txt"})
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(dest, "proof.txt"))
		if err != nil || string(data) != want {
			t.Fatalf("restore %s: %q %v", id, data, err)
		}
	}

	// Scheduled rotation advances its own next_run and coalesces missed runs.
	if _, err = s.catalog.DB.ExecContext(ctx, `UPDATE job_retention_policies SET next_run=1 WHERE job_id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	s.notifyRetention()
	runs = waitRetentionRuns(t, s, job.ID, func(runs []RetentionRun) bool {
		return len(runs) >= 2 && runs[0].Trigger == "scheduled" && runs[0].State == "passed"
	})
	if runs[0].DeletedCount != 0 || runs[0].PlannedDelete != 0 {
		t.Fatalf("protected copies were deleted by scheduled run: %+v", runs[0])
	}
	status, err = s.JobRetentionStatus(ctx, job.ID)
	if err != nil || status.NextRun == nil || !status.NextRun.After(time.Now()) {
		t.Fatalf("scheduled retention did not advance: %+v %v", status.NextRun, err)
	}

	// Prune is a separate controlled operation; an already pruned repo stays valid.
	prune, err := s.QueueStoragePrune(ctx, PrimaryStorageID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.QueueStoragePrune(ctx, PrimaryStorageID); !errors.Is(err, ErrPruneBusy) {
		t.Fatalf("duplicate prune accepted: %v", err)
	}
	waitUntil(t, ctx, func() bool {
		checks, err := s.StorageChecks(ctx, PrimaryStorageID)
		if err != nil || len(checks.Prunes) == 0 {
			return false
		}
		return checks.Prunes[0].ID == prune.ID && checks.Prunes[0].State == "passed"
	})
	if err = s.repo.check(ctx, true); err != nil {
		t.Fatalf("repository check after retention/prune: %v", err)
	}
	var auditCount int
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action='job.retention_completed'`).Scan(&auditCount); err != nil || auditCount < 2 {
		t.Fatalf("retention completion was not audited: %d %v", auditCount, err)
	}
}

func TestRetentionIsolatesSharedRepositoryJobsAndExternalSnapshots(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	started := false
	defer func() {
		cancel()
		if started {
			s.WaitStopped()
		}
	}()
	sourceA, jobA, idsA := backupRetentionFixture(t, s, 2)

	// Second source and job share the same repository.
	rootB := privateDir(t)
	if err := os.WriteFile(filepath.Join(rootB, "b.txt"), []byte("source B data"), 0600); err != nil {
		t.Fatal(err)
	}
	sourceB, err := s.Create(ctx, CreateSource{Name: "Second source", Kind: "local", Path: rootB})
	if err != nil {
		t.Fatal(err)
	}
	jobB := createTestBackupJob(t, s, ctx, sourceB, PrimaryStorageID)
	// Job B has no retention policy; its history must remain untouched.
	_ = jobB
	runBackup(t, s, jobB.ID)
	snapsB, err := s.ListSnapshots(ctx, sourceB.ID)
	if err != nil || len(snapsB) != 1 {
		t.Fatalf("source B baseline: %+v %v", snapsB, err)
	}

	// External Restic snapshot and an incomplete bh-pending snapshot are not owned by BackupHub.
	externalDir := privateDir(t)
	if err = os.WriteFile(filepath.Join(externalDir, "external.txt"), []byte("external"), 0600); err != nil {
		t.Fatal(err)
	}
	raw, err := s.repo.run(ctx, nil, "backup", "--json", "--tag", "external-manual", externalDir)
	if err != nil {
		t.Fatal(err)
	}
	var backupSummary struct {
		MessageType string `json:"message_type"`
		SnapshotID  string `json:"snapshot_id"`
	}
	externalID := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if json.Unmarshal([]byte(line), &backupSummary) == nil && backupSummary.MessageType == "summary" {
			externalID = backupSummary.SnapshotID
		}
	}
	if !validResticID(externalID) {
		t.Fatalf("missing external snapshot ID in %s", raw)
	}
	pendingDir := privateDir(t)
	if err = os.WriteFile(filepath.Join(pendingDir, "partial.txt"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	raw, err = s.repo.run(ctx, nil, "backup", "--json", "--tag", "bh-pending", "--tag", "bh-source-"+sourceA.ID, pendingDir)
	if err != nil {
		t.Fatal(err)
	}
	pendingID := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if json.Unmarshal([]byte(line), &backupSummary) == nil && backupSummary.MessageType == "summary" {
			pendingID = backupSummary.SnapshotID
		}
	}
	if !validResticID(pendingID) {
		t.Fatalf("missing incomplete snapshot ID in %s", raw)
	}

	if _, err = s.SetJobRetention(ctx, jobA.ID, JobRetention{Enabled: true, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.QueueJobRetention(ctx, jobA.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	started = true
	runs := waitRetentionRuns(t, s, jobA.ID, func(runs []RetentionRun) bool { return len(runs) == 1 && runs[0].State == "passed" })
	if runs[0].DeletedCount != 1 || !strings.Contains(runs[0].Detail, "неопубликованные снимки Restic: 1") {
		t.Fatalf("shared repository retention report: %+v", runs[0])
	}
	snapsA, err := s.ListSnapshots(ctx, sourceA.ID)
	if err != nil || len(snapsA) != 1 || snapsA[0].ID != idsA[1] {
		t.Fatalf("job A isolation failed: %+v %v", snapsA, err)
	}
	snapsB, err = s.ListSnapshots(ctx, sourceB.ID)
	if err != nil || len(snapsB) != 1 {
		t.Fatalf("job A removed job B snapshots: %+v %v", snapsB, err)
	}
	autoPrunes := waitPruneRuns(t, s, PrimaryStorageID, func(runs []PruneRun) bool {
		return len(runs) == 1 && runs[0].State == "passed" && runs[0].Origin == "retention"
	})
	if autoPrunes[0].RetentionRunID != runs[0].ID {
		t.Fatalf("automatic prune not linked to retention: %+v", autoPrunes[0])
	}
	resticSnaps := resticSnapshotSet(t, s.repo)
	if _, ok := resticSnaps[externalID]; !ok {
		t.Fatal("external snapshot was removed by BackupHub retention")
	}
	if _, ok := resticSnaps[pendingID]; !ok {
		t.Fatal("incomplete Restic snapshot was removed automatically")
	}

	manual, err := s.QueueStoragePrune(ctx, PrimaryStorageID)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, ctx, func() bool {
		checks, err := s.StorageChecks(ctx, PrimaryStorageID)
		return err == nil && len(checks.Prunes) > 0 && checks.Prunes[0].ID == manual.ID && checks.Prunes[0].State == "passed"
	})
	resticSnaps = resticSnapshotSet(t, s.repo)
	if _, ok := resticSnaps[externalID]; !ok {
		t.Fatal("prune removed an external snapshot")
	}
	dest, err := s.RestoreToNewDirectory(ctx, snapsB[0].ID, []string{"b.txt"})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dest, "b.txt"))
	if err != nil || string(data) != "source B data" {
		t.Fatalf("job B restore after shared prune: %q %v", data, err)
	}
	if err = s.repo.check(ctx, true); err != nil {
		t.Fatalf("shared repository check: %v", err)
	}
}

func TestRetentionContinuesIdempotentlyAfterPartialResticFailure(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	source, job, ids := backupRetentionFixture(t, s, 2)
	resticPath, err := exec.LookPath("restic")
	if err != nil {
		t.Fatal(err)
	}
	bin := privateDir(t)
	counter := filepath.Join(bin, "forget-count")
	wrapper := fmt.Sprintf("#!/bin/sh\nis_forget=0\nfor arg in \"$@\"; do [ \"$arg\" = \"forget\" ] && is_forget=1; done\nif [ \"$is_forget\" = 1 ]; then\n n=0\n [ -f %s ] && n=$(cat %s)\n n=$((n+1))\n echo \"$n\" > %s\n if [ \"$n\" -ge 2 ]; then\n  echo 'injected partial forget failure' >&2\n  exit 1\n fi\nfi\nexec %s \"$@\"\n",
		strconvQuote(counter), strconvQuote(counter), strconvQuote(counter), strconvQuote(resticPath))
	if err = os.WriteFile(filepath.Join(bin, "restic"), []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	first, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	oldPath := os.Getenv("PATH")
	t.Cleanup(func() { _ = os.Setenv("PATH", oldPath) })
	if err = os.Setenv("PATH", bin+":"+oldPath); err != nil {
		t.Fatal(err)
	}
	s.executeRetention(ctx, first.ID)
	failed, err := s.loadRetentionRun(ctx, s.catalog.DB, first.ID)
	if err != nil || failed.State != "failed" || failed.Detail == "" {
		t.Fatalf("injected failure was not recorded: %+v %v", failed, err)
	}
	// The marker of the first item was removed, but its data snapshot and
	// catalog entry remain available for safe retry and restore.
	snaps, err := s.ListSnapshots(ctx, source.ID)
	if err != nil || len(snaps) != 2 {
		t.Fatalf("partial failure lost catalog entries: %+v %v", snaps, err)
	}
	if !strings.Contains(failed.Detail, "удаление снимка данных") {
		t.Fatalf("wrong failure detail: %s", failed.Detail)
	}
	if len(failed.Items) != 1 || failed.Items[0].State != "marker_removed" {
		t.Fatalf("partial deletion state was not preserved: %+v", failed.Items)
	}
	partialSnap, err := s.Snapshot(ctx, ids[0])
	if err != nil || !partialSnap.PartialDeletion {
		t.Fatalf("partial snapshot status not exposed: %+v %v", partialSnap, err)
	}
	if _, err = s.SetSnapshotPinned(ctx, ids[0], true); !errors.Is(err, ErrSnapshotPartial) {
		t.Fatalf("partially deleted snapshot accepted for pin: %v", err)
	}
	partialSnap, err = s.Snapshot(ctx, ids[0])
	if err != nil || partialSnap.Pinned {
		t.Fatalf("failed pin changed pinned state: %+v %v", partialSnap, err)
	}
	if _, err = ReconcileRecoveryRepository(ctx, s.catalog, PrimaryStorageID); err != nil {
		t.Fatalf("recovery reconcile rejected pending retention deletion: %v", err)
	}
	if err = os.Setenv("PATH", oldPath); err != nil {
		t.Fatal(err)
	}
	// Disabling the policy must not resurrect an already-started deletion or
	// delete the untouched snapshot that the changed policy keeps. Only the
	// already-started cleanup remains eligible for the manual run.
	if _, err = s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: false, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	status, err := s.JobRetentionStatus(ctx, job.ID)
	if err != nil || len(status.Preview.Delete) != 1 || status.Preview.Delete[0].SnapshotID != ids[0] ||
		!strings.Contains(status.Preview.Delete[0].Reason, "ранее начатого удаления") {
		t.Fatalf("disabled policy must show only completion of started deletion: %+v %v", status.Preview, err)
	}
	second, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.executeRetention(ctx, second.ID)
	passed, err := s.loadRetentionRun(ctx, s.catalog.DB, second.ID)
	if err != nil || passed.State != "passed" || passed.DeletedCount != 1 || passed.PlannedDelete != 1 {
		t.Fatalf("idempotent retry failed: %+v %v", passed, err)
	}
	snaps, err = s.ListSnapshots(ctx, source.ID)
	if err != nil || len(snaps) != 1 || snaps[0].ID != ids[1] {
		t.Fatalf("retry kept wrong snapshots: %+v %v", snaps, err)
	}
	dest, err := s.RestoreToNewDirectory(ctx, ids[1], []string{"proof.txt"})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dest, "proof.txt"))
	if err != nil || string(data) != "version 2" {
		t.Fatalf("remaining copy not restorable: %q %v", data, err)
	}
	if err = s.repo.check(ctx, false); err != nil {
		t.Fatalf("repository check after retry: %v", err)
	}
}

func strconvQuote(value string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(value, `\`, `\\`), `"`, `\"`) + `"`
}

func TestRetentionOwnershipIsolationForSameSourceAndLegacySnapshots(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	started := false
	defer func() {
		cancel()
		if started {
			s.WaitStopped()
		}
	}()
	source, jobA, idsA := backupRetentionFixture(t, s, 3)
	jobB := createTestBackupJob(t, s, ctx, source, PrimaryStorageID)
	runBackup(t, s, jobB.ID)
	snapsBefore, err := s.ListSnapshots(ctx, source.ID)
	if err != nil || len(snapsBefore) != 4 {
		t.Fatalf("baseline snapshots: %+v %v", snapsBefore, err)
	}
	var idB string
	for _, snap := range snapsBefore {
		if snap.ID != idsA[0] && snap.ID != idsA[1] && snap.ID != idsA[2] {
			idB = snap.ID
		}
	}
	if idB == "" {
		t.Fatal("job B snapshot not found")
	}
	// Simulate an old/recovered snapshot without confirmed job ownership.
	if _, err = s.catalog.DB.ExecContext(ctx, `UPDATE file_snapshots SET run_id=NULL WHERE snapshot_id=?`, idsA[0]); err != nil {
		t.Fatal(err)
	}
	// Missing Restic objects alone must never authorize deleting foreign or
	// unowned snapshots.
	markerFor := func(snapshotID string) string {
		var marker string
		if err := s.catalog.DB.QueryRowContext(ctx, `SELECT sp.manifest_ref FROM snapshots sp WHERE sp.id=?`, snapshotID).Scan(&marker); err != nil {
			t.Fatal(err)
		}
		return marker
	}
	if _, err = s.repo.run(ctx, nil, "forget", markerFor(idB), markerFor(idsA[0])); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetJobRetention(ctx, jobA.ID, JobRetention{Enabled: true, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	status, err := s.JobRetentionStatus(ctx, jobA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Preview.Delete) != 1 || status.Preview.Delete[0].SnapshotID != idsA[1] ||
		len(status.Preview.Keep) != 1 || status.Preview.Keep[0].SnapshotID != idsA[2] {
		t.Fatalf("ownership scope selected wrong candidates: %+v", status.Preview)
	}
	if len(status.Preview.Excluded) != 2 || status.Preview.ExcludedOtherJobs != 1 {
		t.Fatalf("excluded snapshots not explained: %+v", status.Preview)
	}
	reasons := map[string]string{}
	for _, item := range status.Preview.Excluded {
		reasons[item.SnapshotID] = item.Reason
	}
	if !strings.Contains(reasons[idsA[0]], "не подтверждена") || !strings.Contains(reasons[idB], "другого задания") {
		t.Fatalf("missing exclusion reasons: %+v", status.Preview.Excluded)
	}
	if _, err = s.QueueJobRetention(ctx, jobA.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	started = true
	runs := waitRetentionRuns(t, s, jobA.ID, func(runs []RetentionRun) bool {
		return len(runs) == 1 && runs[0].State == "passed"
	})
	if runs[0].DeletedCount != 1 {
		t.Fatalf("unexpected deletion count: %+v", runs[0])
	}
	remaining, err := s.ListSnapshots(ctx, source.ID)
	if err != nil || len(remaining) != 3 {
		t.Fatalf("legacy/other-job snapshots were removed: %+v %v", remaining, err)
	}
	present := map[string]bool{}
	for _, snap := range remaining {
		present[snap.ID] = true
	}
	for _, keep := range []string{idsA[0], idsA[2], idB} {
		if !present[keep] {
			t.Fatalf("protected snapshot %s missing: %+v", keep, remaining)
		}
	}
	if present[idsA[1]] {
		t.Fatalf("owned old snapshot %s was not deleted", idsA[1])
	}
}

func TestPartialDeletionPinConflictAndCrashRecoveryWithChangedPolicy(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	started := false
	defer func() {
		cancel()
		if started {
			s.WaitStopped()
		}
	}()
	source, job, ids := backupRetentionFixture(t, s, 3)
	if _, err := s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	queued, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	var snapshotID, markerID, resticID string
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT snapshot_id,marker_id,restic_id FROM retention_items
		WHERE run_id=? ORDER BY committed_at DESC,snapshot_id DESC LIMIT 1`, queued.ID).
		Scan(&snapshotID, &markerID, &resticID); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash after Restic forgot the manifest but before the journal
	// state and run state were updated.
	if _, err = s.repo.run(ctx, nil, "forget", markerID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.catalog.DB.ExecContext(ctx, `UPDATE retention_runs SET state='running',started_at=? WHERE id=?`,
		time.Now().UnixMilli(), queued.ID); err != nil {
		t.Fatal(err)
	}
	partial, err := s.Snapshot(ctx, snapshotID)
	if err != nil {
		t.Fatal(err)
	}
	if partial.Pinned || partial.PartialDeletion {
		t.Fatalf("unexpected snapshot state before pin check: %+v", partial)
	}
	if _, err = s.SetSnapshotPinned(ctx, snapshotID, true); !errors.Is(err, ErrSnapshotPartial) {
		t.Fatalf("crash-partial snapshot accepted for pin: %v", err)
	}
	partial, err = s.Snapshot(ctx, snapshotID)
	if err != nil || partial.Pinned {
		t.Fatalf("partial snapshot became pinned: %+v %v", partial, err)
	}
	if _, err = ReconcileRecoveryRepository(ctx, s.catalog, PrimaryStorageID); err != nil {
		t.Fatalf("recovery reconcile rejected crash-between-forget-and-state-write: %v", err)
	}
	// Simulate restart recovery: the interrupted run returns to queued with its
	// durable planned plan intact, then policy is disabled before it resumes.
	if err = s.recoverRetention(ctx); err != nil {
		t.Fatal(err)
	}
	var queuedState string
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT state FROM retention_runs WHERE id=?`, queued.ID).Scan(&queuedState); err != nil || queuedState != "queued" {
		t.Fatalf("interrupted run was not requeued: %s %v", queuedState, err)
	}
	if _, err = s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: false, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	var plannedState string
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT state FROM retention_items WHERE run_id=? AND snapshot_id=?`, queued.ID, snapshotID).Scan(&plannedState); err != nil || plannedState != "planned" {
		t.Fatalf("durable planned intent was destroyed before Restic check: %s %v", plannedState, err)
	}
	if err = s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	started = true
	runs := waitRetentionRuns(t, s, job.ID, func(runs []RetentionRun) bool {
		if len(runs) != 1 || runs[0].State != "passed" {
			return false
		}
		return runs[0].ID == queued.ID
	})
	if runs[0].DeletedCount != 1 || runs[0].PlannedDelete != 2 {
		t.Fatalf("recovered run did not finish only started item: %+v", runs[0])
	}
	waitPruneRuns(t, s, PrimaryStorageID, func(prunes []PruneRun) bool {
		return len(prunes) == 1 && prunes[0].State == "passed" && prunes[0].Origin == "retention"
	})
	remaining, err := s.ListSnapshots(ctx, source.ID)
	if err != nil || len(remaining) != 2 {
		t.Fatalf("wrong remaining snapshots after recovered deletion: %+v %v", remaining, err)
	}
	present := map[string]bool{}
	for _, snap := range remaining {
		present[snap.ID] = true
	}
	untouched := ""
	for _, id := range ids {
		if id != snapshotID && id != ids[2] {
			untouched = id
		}
	}
	if present[snapshotID] || !present[untouched] || !present[ids[2]] {
		t.Fatalf("started/untouched selection wrong: present=%+v snapshot=%s untouched=%s newest=%s", present, snapshotID, untouched, ids[2])
	}
	resticSnaps := resticSnapshotSet(t, s.repo)
	if _, ok := resticSnaps[resticID]; ok {
		t.Fatalf("native snapshot %s was not finished", resticID)
	}
	if _, ok := resticSnaps[markerID]; ok {
		t.Fatalf("marker snapshot %s still exists", markerID)
	}
	if _, ok := resticSnaps[expectedResticID(t, s, untouched)]; !ok {
		t.Fatal("untouched snapshot native object disappeared")
	}
	if _, ok := resticSnaps[expectedResticID(t, s, ids[2])]; !ok {
		t.Fatal("newest snapshot native object disappeared")
	}
	if _, err = ReconcileRecoveryRepository(ctx, s.catalog, PrimaryStorageID); err != nil {
		t.Fatalf("recovery reconcile after completion: %v", err)
	}
	for id, want := range map[string]string{untouched: "version 1", ids[2]: "version 3"} {
		dest, err := s.RestoreToNewDirectory(ctx, id, []string{"proof.txt"})
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(dest, "proof.txt"))
		if err != nil || string(data) != want {
			t.Fatalf("restore %s: %q %v", id, data, err)
		}
	}
}

func expectedResticID(t *testing.T, s *Service, snapshotID string) string {
	t.Helper()
	var resticID string
	if err := s.catalog.DB.QueryRow(`SELECT restic_id FROM file_snapshots WHERE snapshot_id=?`, snapshotID).Scan(&resticID); err != nil {
		t.Fatal(err)
	}
	return resticID
}

func TestRetentionAndJobEditsConflictWhileRotationRunning(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	_, job, _ := backupRetentionFixture(t, s, 1)
	if _, err := s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, KeepLast: 1, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	run, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.catalog.DB.ExecContext(ctx, `UPDATE retention_runs SET state='running',started_at=? WHERE id=?`,
		time.Now().UnixMilli(), run.ID); err != nil {
		t.Fatal(err)
	}
	before, err := s.JobRetentionStatus(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, KeepLast: 9, DailyDays: 3, Timezone: "Europe/Moscow"}); !errors.Is(err, ErrRetentionRunning) {
		t.Fatalf("running retention allowed policy change: %v", err)
	}
	after, err := s.JobRetentionStatus(ctx, job.ID)
	if err != nil || after.Policy != before.Policy {
		t.Fatalf("policy changed despite conflict: before=%+v after=%+v err=%v", before.Policy, after.Policy, err)
	}
	jobsBefore, err := s.ListJobs(ctx)
	if err != nil || len(jobsBefore) != 1 {
		t.Fatalf("baseline jobs: %+v %v", jobsBefore, err)
	}
	_, err = s.UpdateJob(ctx, job.ID, CreateBackupJob{
		Name: "Changed during retention", SourceID: job.SourceID, RepositoryID: PrimaryStorageID,
		Schedule: ScheduleProfile{Mode: "interval", IntervalUnit: "minutes", IntervalValue: 5, FirstRun: "2099-01-01T02:00", Timezone: "UTC"},
	})
	if !errors.Is(err, ErrRetentionRunning) {
		t.Fatalf("running retention allowed job edit: %v", err)
	}
	jobsAfter, err := s.ListJobs(ctx)
	if err != nil || len(jobsAfter) != 1 || jobsAfter[0].Name != jobsBefore[0].Name ||
		jobsAfter[0].SourceID != jobsBefore[0].SourceID || jobsAfter[0].RepositoryID != jobsBefore[0].RepositoryID {
		t.Fatalf("job changed despite conflict: before=%+v after=%+v err=%v", jobsBefore, jobsAfter, err)
	}
}

func TestQueuedRetentionCompletesStartedDeletionAfterJobDestinationChange(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	started := false
	defer func() {
		cancel()
		if started {
			s.WaitStopped()
		}
	}()
	source, job, ids := backupRetentionFixture(t, s, 2)
	if _, err := s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	queued, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	var snapshotID, markerID string
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT snapshot_id,marker_id FROM retention_items WHERE run_id=?`, queued.ID).
		Scan(&snapshotID, &markerID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.repo.run(ctx, nil, "forget", markerID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.catalog.DB.ExecContext(ctx, `UPDATE retention_runs SET state='running',started_at=? WHERE id=?`,
		time.Now().UnixMilli(), queued.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.recoverRetention(ctx); err != nil {
		t.Fatal(err)
	}
	second, err := s.RegisterStorage(ctx, "Second storage", filepath.Join(privateDir(t), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	updated, err := s.UpdateJob(ctx, job.ID, CreateBackupJob{
		Name: "Moved destination", SourceID: source.ID, RepositoryID: second.ID,
		Schedule: ScheduleProfile{Mode: "interval", IntervalUnit: "minutes", IntervalValue: 5, FirstRun: "2099-01-01T02:00", Timezone: "UTC"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.RepositoryID != second.ID || updated.Name != "Moved destination" {
		t.Fatalf("job destination change not applied: %+v", updated)
	}
	if err = s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	started = true
	runs := waitRetentionRuns(t, s, job.ID, func(runs []RetentionRun) bool {
		return len(runs) == 1 && runs[0].ID == queued.ID && runs[0].State == "passed"
	})
	if runs[0].DeletedCount != 1 || runs[0].PlannedDelete != 1 {
		t.Fatalf("old destination run did not finish started deletion only: %+v", runs[0])
	}
	waitPruneRuns(t, s, PrimaryStorageID, func(prunes []PruneRun) bool {
		return len(prunes) == 1 && prunes[0].State == "passed" && prunes[0].Origin == "retention"
	})
	remaining, err := s.ListSnapshots(ctx, source.ID)
	if err != nil || len(remaining) != 1 || remaining[0].ID != ids[1] {
		t.Fatalf("untouched snapshot at old destination was lost: %+v %v", remaining, err)
	}
	if _, err = ReconcileRecoveryRepository(ctx, s.catalog, PrimaryStorageID); err != nil {
		t.Fatalf("recovery reconcile old destination: %v", err)
	}
	dest, err := s.RestoreToNewDirectory(ctx, ids[1], []string{"proof.txt"})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dest, "proof.txt"))
	if err != nil || string(data) != "version 2" {
		t.Fatalf("remaining old-destination copy: %q %v", data, err)
	}
	status, err := s.JobRetentionStatus(ctx, job.ID)
	if err != nil || len(status.Preview.Delete) != 0 {
		t.Fatalf("new destination unexpectedly plans old deletion: %+v %v", status.Preview, err)
	}
}

func TestPinnedSnapshotWithMissingObjectIsNotDeleted(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	source, job, ids := backupRetentionFixture(t, s, 2)
	if pinned, err := s.SetSnapshotPinned(ctx, ids[0], true); err != nil || !pinned.Pinned {
		t.Fatalf("pin failed: %+v %v", pinned, err)
	}
	var markerID string
	if err := s.catalog.DB.QueryRowContext(ctx, `SELECT manifest_ref FROM snapshots WHERE id=?`, ids[0]).Scan(&markerID); err != nil {
		t.Fatal(err)
	}
	// Missing object alone must not turn a pinned snapshot into a deletion
	// candidate: there is no durable retention_items intent for it.
	if _, err := s.repo.run(ctx, nil, "forget", markerID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	status, err := s.JobRetentionStatus(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Preview.Delete) != 0 {
		t.Fatalf("missing object alone made pinned snapshot deletable: %+v", status.Preview)
	}
	foundPinnedReason := false
	for _, list := range [][]RetentionPreviewItem{status.Preview.Keep, status.Preview.Excluded} {
		for _, item := range list {
			if item.SnapshotID == ids[0] && item.Pinned && strings.Contains(item.Reason, "закреплён") {
				foundPinnedReason = true
			}
		}
	}
	if !foundPinnedReason {
		t.Fatalf("pinned partial snapshot reason missing: keep=%+v excluded=%+v", status.Preview.Keep, status.Preview.Excluded)
	}
	run, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.executeRetention(ctx, run.ID)
	done, err := s.loadRetentionRun(ctx, s.catalog.DB, run.ID)
	if err != nil || done.State != "passed" || done.DeletedCount != 0 {
		t.Fatalf("unexpected retention result for pinned partial: %+v %v", done, err)
	}
	remaining, err := s.ListSnapshots(ctx, source.ID)
	if err != nil || len(remaining) != 2 {
		t.Fatalf("pinned snapshot was removed due to missing object: %+v %v", remaining, err)
	}
	pinned, err := s.Snapshot(ctx, ids[0])
	if err != nil || !pinned.Pinned {
		t.Fatalf("pinned state lost: %+v %v", pinned, err)
	}
	resticSnaps := resticSnapshotSet(t, s.repo)
	if _, ok := resticSnaps[expectedResticID(t, s, ids[0])]; !ok {
		t.Fatal("pinned snapshot native object was removed")
	}
}

func TestRetentionMigrationFromV16KeepsSnapshotsAndDisablesDeletion(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	source, job, ids := backupRetentionFixture(t, s, 1)
	state := s.catalog.DataDir
	s.catalog.Close()
	c, err := catalog.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"DROP TABLE IF EXISTS retention_items",
		"DROP TABLE IF EXISTS retention_runs",
		"DROP TABLE IF EXISTS job_retention_policies",
		"DROP TABLE IF EXISTS prune_runs",
		"ALTER TABLE file_snapshots DROP COLUMN pinned",
		"PRAGMA user_version=16",
	} {
		if _, err = c.DB.ExecContext(ctx, statement); err != nil {
			t.Fatalf("prepare v16 fixture (%s): %v", statement, err)
		}
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := catalog.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var version, snapshots, pinned, policies int
	if err = reopened.DB.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != catalog.SchemaVersion {
		t.Fatalf("schema was not migrated: %d %v", version, err)
	}
	if err = reopened.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM file_snapshots WHERE pinned=0").Scan(&pinned); err != nil {
		t.Fatal(err)
	}
	if err = reopened.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM snapshots WHERE state='committed'").Scan(&snapshots); err != nil {
		t.Fatal(err)
	}
	if err = reopened.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM job_retention_policies").Scan(&policies); err != nil {
		t.Fatal(err)
	}
	if pinned != 1 || snapshots != 1 || policies != 0 {
		t.Fatalf("v16 migration lost data: pinned=%d snapshots=%d policies=%d", pinned, snapshots, policies)
	}
	v, err := vault.Open(reopened)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(ctx, reopened, v, "", "")
	if err != nil {
		t.Fatal(err)
	}
	status, err := svc.JobRetentionStatus(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Policy.Enabled || len(status.Preview.Delete) != 0 || len(status.Preview.Keep) != 1 {
		t.Fatalf("upgraded installation must default to retain-all: %+v", status)
	}
	remaining, err := svc.ListSnapshots(ctx, source.ID)
	if err != nil || len(remaining) != 1 || remaining[0].ID != ids[0] {
		t.Fatalf("upgraded snapshots changed: %+v %v", remaining, err)
	}
}

func TestStorageSpaceWarningBoundaries(t *testing.T) {
	if got := storageSpaceWarning(10<<30, 10<<30); got != "" {
		t.Fatalf("unexpected warning for full space: %q", got)
	}
	if got := storageSpaceWarning(512<<20, 10<<30); !strings.Contains(got, "5.0%") {
		t.Fatalf("low percent not reported: %q", got)
	}
	if got := storageSpaceWarning(512<<20, 100<<30); !strings.Contains(got, "менее 1 ГиБ") {
		t.Fatalf("small free space not reported: %q", got)
	}
}

func previewItemTexts(item RetentionPreviewItem) string {
	return item.Reason + " | " + strings.Join(item.Reasons, " | ")
}

func TestRetentionPreviewExplainsAllMatchedRulesWithoutSideEffects(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	source, job, ids := backupRetentionFixture(t, s, 3)
	location, err := time.LoadLocation("Asia/Irkutsk")
	if err != nil {
		t.Fatal(err)
	}
	nowLocal := time.Now().In(location)
	dayStart := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, location)
	stamps := map[string]time.Time{
		ids[2]: dayStart.AddDate(0, 0, -1).Add(12 * time.Hour),
		ids[1]: dayStart.AddDate(0, 0, -2).Add(12 * time.Hour),
		ids[0]: dayStart.AddDate(0, 0, -3).Add(12 * time.Hour),
	}
	for id, at := range stamps {
		if _, err = s.catalog.DB.ExecContext(ctx, `UPDATE file_snapshots SET committed_at=? WHERE snapshot_id=?`, at.UTC().Format(time.RFC3339Nano), id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.SetSnapshotPinned(ctx, ids[1], true); err != nil {
		t.Fatal(err)
	}
	beforeSnapshots, err := s.ListSnapshots(ctx, source.ID)
	if err != nil || len(beforeSnapshots) != 3 {
		t.Fatalf("snapshot fixture: %+v %v", beforeSnapshots, err)
	}
	beforeRestic := resticSnapshotSet(t, s.repo)
	preview, err := s.PreviewJobRetention(ctx, job.ID, &JobRetention{
		Enabled: true, KeepLast: 1, DailyDays: 1, Timezone: "Asia/Irkutsk",
	})
	if err != nil {
		t.Fatal(err)
	}
	keepItems := map[string]RetentionPreviewItem{}
	for _, item := range preview.Keep {
		keepItems[item.SnapshotID] = item
	}
	if len(keepItems) != 2 || len(preview.Delete) != 1 || preview.Delete[0].SnapshotID != ids[0] {
		t.Fatalf("unexpected preview plan: %+v", preview)
	}
	currentText := previewItemTexts(keepItems[ids[2]])
	if !strings.Contains(currentText, "Актуальная последняя успешно проверенная копия") ||
		!strings.Contains(currentText, "Ежедневный снимок за "+dayStart.AddDate(0, 0, -1).Format("02.01.2006")) {
		t.Fatalf("current snapshot rules missing: %q", currentText)
	}
	pinnedText := previewItemTexts(keepItems[ids[1]])
	if !strings.Contains(pinnedText, "Снимок закреплён") ||
		!strings.Contains(pinnedText, "Дополнительный последний снимок (1 из 1)") {
		t.Fatalf("all applicable rules for pinned snapshot missing: %q", pinnedText)
	}
	if len(keepItems[ids[1]].Reasons) < 2 {
		t.Fatalf("structured reasons missing: %+v", keepItems[ids[1]])
	}
	var policies, runs, items int
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM job_retention_policies WHERE job_id=?`, job.ID).Scan(&policies); err != nil {
		t.Fatal(err)
	}
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM retention_runs WHERE job_id=?`, job.ID).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM retention_items`).Scan(&items); err != nil {
		t.Fatal(err)
	}
	if policies != 0 || runs != 0 || items != 0 {
		t.Fatalf("preview persisted policy or retention state: policies=%d runs=%d items=%d", policies, runs, items)
	}
	afterSnapshots, err := s.ListSnapshots(ctx, source.ID)
	if err != nil || len(afterSnapshots) != 3 {
		t.Fatalf("preview changed snapshots: %+v %v", afterSnapshots, err)
	}
	afterRestic := resticSnapshotSet(t, s.repo)
	if len(afterRestic) != len(beforeRestic) {
		t.Fatalf("preview changed Restic snapshots: before=%d after=%d", len(beforeRestic), len(afterRestic))
	}
}

func TestRetentionStoredOldPolicyIsPreservedAndUsesNewSemantics(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	source, job, ids := backupRetentionFixture(t, s, 3)
	location, err := time.LoadLocation("Asia/Irkutsk")
	if err != nil {
		t.Fatal(err)
	}
	nowLocal := time.Now().In(location)
	dayStart := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, location)
	for index, id := range ids {
		at := dayStart.AddDate(0, 0, -(3 - index)).Add(12 * time.Hour)
		if _, err = s.catalog.DB.ExecContext(ctx, `UPDATE file_snapshots SET committed_at=? WHERE snapshot_id=?`, at.UTC().Format(time.RFC3339Nano), id); err != nil {
			t.Fatal(err)
		}
	}
	future := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Millisecond)
	updated := "2026-01-02T03:04:05Z"
	if _, err = s.catalog.DB.ExecContext(ctx, `INSERT INTO job_retention_policies
		(job_id,enabled,keep_last,daily_days,weekly_weeks,monthly_months,yearly_years,min_age_days,timezone,schedule_interval_hours,next_run,updated_at)
		VALUES(?,1,1,0,0,0,0,0,'Asia/Irkutsk',24,?,?)`, job.ID, future.UnixMilli(), updated); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(ctx, s.catalog, s.vault, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = restarted.Start(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	cancel()
	restarted.WaitStopped()
	checkCtx := context.Background()

	var enabled, keepLast, daily, weekly, monthly, yearly, minAge, interval int
	var timezone, storedUpdated string
	var nextRun int64
	if err = restarted.catalog.DB.QueryRowContext(checkCtx, `SELECT enabled,keep_last,daily_days,weekly_weeks,monthly_months,yearly_years,min_age_days,timezone,schedule_interval_hours,next_run,updated_at
		FROM job_retention_policies WHERE job_id=?`, job.ID).Scan(
		&enabled, &keepLast, &daily, &weekly, &monthly, &yearly, &minAge, &timezone, &interval, &nextRun, &storedUpdated); err != nil {
		t.Fatal(err)
	}
	if enabled != 1 || keepLast != 1 || daily != 0 || weekly != 0 || monthly != 0 || yearly != 0 || minAge != 0 ||
		timezone != "Asia/Irkutsk" || interval != 24 || nextRun != future.UnixMilli() || storedUpdated != updated {
		t.Fatalf("stored policy was changed during restart: enabled=%d keep=%d tz=%s interval=%d next=%d updated=%s",
			enabled, keepLast, timezone, interval, nextRun, storedUpdated)
	}
	var runCount int
	if err = restarted.catalog.DB.QueryRowContext(checkCtx, `SELECT COUNT(*) FROM retention_runs WHERE job_id=?`, job.ID).Scan(&runCount); err != nil || runCount != 0 {
		t.Fatalf("upgrade started unscheduled retention: count=%d err=%v", runCount, err)
	}
	status, err := restarted.JobRetentionStatus(checkCtx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Policy.KeepLast != 1 || status.Policy.Timezone != "Asia/Irkutsk" || status.NextRun == nil || !status.NextRun.Equal(future) {
		t.Fatalf("stored settings changed in status: %+v", status)
	}
	if len(status.Preview.Keep) != 2 || len(status.Preview.Delete) != 1 {
		t.Fatalf("new semantics were not applied to stored keep_last=1: %+v", status.Preview)
	}
	keep := map[string]bool{}
	for _, item := range status.Preview.Keep {
		keep[item.SnapshotID] = true
	}
	if !keep[ids[2]] || !keep[ids[1]] {
		t.Fatalf("unexpected kept snapshots under stored policy: %+v", status.Preview)
	}
	remaining, err := restarted.ListSnapshots(checkCtx, source.ID)
	if err != nil || len(remaining) != 3 {
		t.Fatalf("status/preview changed existing snapshots: %+v %v", remaining, err)
	}
}

func snapshotItemSet(items []RetentionItem) map[string]bool {
	out := map[string]bool{}
	for _, item := range items {
		out[item.SnapshotID] = true
	}
	return out
}

func previewDeleteSet(items []RetentionPreviewItem) map[string]bool {
	out := map[string]bool{}
	for _, item := range items {
		out[item.SnapshotID] = true
	}
	return out
}

func TestRetentionPreviewManualAndScheduledSharePlan(t *testing.T) {
	requireIntegrationRestic(t)
	s := serviceFixture(t)
	ctx := context.Background()
	_, job, _ := backupRetentionFixture(t, s, 3)
	if _, err := s.SetJobRetention(ctx, job.ID, JobRetention{
		Enabled: true, KeepLast: 1, Timezone: "UTC", ScheduleIntervalHours: 24,
	}); err != nil {
		t.Fatal(err)
	}
	preview, err := s.PreviewJobRetention(ctx, job.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Delete) != 1 {
		t.Fatalf("unexpected preview delete plan: %+v", preview)
	}
	previewDelete := previewDeleteSet(preview.Delete)
	manual, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if manual.Trigger != "manual" || len(manual.Items) != 1 || !previewDelete[manual.Items[0].SnapshotID] {
		t.Fatalf("manual plan differs from preview: preview=%v run=%+v", previewDelete, manual)
	}
	if _, err = s.catalog.DB.ExecContext(ctx, `UPDATE retention_runs SET state='passed',finished_at=? WHERE id=?`,
		time.Now().UnixMilli(), manual.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.catalog.DB.ExecContext(ctx, `UPDATE job_retention_policies SET next_run=1 WHERE job_id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.enqueueScheduledRetention(ctx, job.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	runs, err := s.retentionRuns(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	var scheduled *RetentionRun
	for index := range runs {
		if runs[index].Trigger == "scheduled" {
			scheduled = &runs[index]
			break
		}
	}
	if scheduled == nil {
		t.Fatalf("scheduled retention was not queued: %+v", runs)
	}
	if len(scheduled.Items) != 1 || !previewDelete[scheduled.Items[0].SnapshotID] {
		t.Fatalf("scheduled plan differs from preview/manual: preview=%v run=%+v", previewDelete, scheduled)
	}
	if items := snapshotItemSet(manual.Items); len(items) != len(scheduled.Items) || !items[scheduled.Items[0].SnapshotID] {
		t.Fatalf("manual and scheduled item sets differ: %+v %+v", manual.Items, scheduled.Items)
	}
}

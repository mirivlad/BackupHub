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
	if len(preview.Delete) != 2 || len(preview.Keep) != 1 || preview.Keep[0].SnapshotID != ids[2] {
		t.Fatalf("unexpected exact preview before enable: %+v", preview)
	}
	if _, err = s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, KeepLast: 0, Timezone: "UTC"}); !errors.Is(err, ErrRetentionInvalid) {
		t.Fatalf("enabled empty policy accepted: %v", err)
	}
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
	if runs[0].ID != run.ID || runs[0].DeletedCount != 1 || !strings.Contains(runs[0].Detail, "Удалено снимков: 1") {
		t.Fatalf("unexpected completed retention run: %+v", runs[0])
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

	if _, err = s.SetJobRetention(ctx, jobA.ID, JobRetention{Enabled: true, KeepLast: 1, Timezone: "UTC"}); err != nil {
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
	resticSnaps := resticSnapshotSet(t, s.repo)
	if _, ok := resticSnaps[externalID]; !ok {
		t.Fatal("external snapshot was removed by BackupHub retention")
	}
	if _, ok := resticSnaps[pendingID]; !ok {
		t.Fatal("incomplete Restic snapshot was removed automatically")
	}

	if _, err = s.QueueStoragePrune(ctx, PrimaryStorageID); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, ctx, func() bool {
		checks, err := s.StorageChecks(ctx, PrimaryStorageID)
		return err == nil && len(checks.Prunes) > 0 && checks.Prunes[0].State == "passed"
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
	if _, err = s.SetJobRetention(ctx, job.ID, JobRetention{Enabled: true, KeepLast: 1, Timezone: "UTC"}); err != nil {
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
	if _, err = ReconcileRecoveryRepository(ctx, s.catalog, PrimaryStorageID); err != nil {
		t.Fatalf("recovery reconcile rejected pending retention deletion: %v", err)
	}
	if err = os.Setenv("PATH", oldPath); err != nil {
		t.Fatal(err)
	}
	second, err := s.QueueJobRetention(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.executeRetention(ctx, second.ID)
	passed, err := s.loadRetentionRun(ctx, s.catalog.DB, second.ID)
	if err != nil || passed.State != "passed" || passed.DeletedCount != 1 {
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

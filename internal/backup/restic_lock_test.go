package backup

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func waitForResticLock(t *testing.T, repo *repository) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		entries, err := os.ReadDir(filepath.Join(repo.path, "locks"))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if !entry.IsDir() && validResticID(entry.Name()) {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("Restic did not acquire a test lock")
}

// A published lock file is not proof that Restic has completed the lock
// acquisition handshake. Wait until check starts loading indexes.
type checkLockReady struct {
	once   sync.Once
	output boundedOutput
	ready  chan struct{}
}

func (w *checkLockReady) Write(p []byte) (int, error) {
	n, err := w.output.Write(p)
	if strings.Contains(w.output.String(), "load indexes") {
		w.once.Do(func() { close(w.ready) })
	}
	return n, err
}
func observeCheckLock(t *testing.T, cmd *exec.Cmd) *checkLockReady {
	t.Helper()
	w := &checkLockReady{output: boundedOutput{max: 8192}, ready: make(chan struct{})}
	cmd.Stdout = w
	return w
}
func waitCheckReady(t *testing.T, w *checkLockReady) {
	t.Helper()
	select {
	case <-w.ready:
	case <-time.After(15 * time.Second):
		t.Fatal("Restic did not finish acquiring exclusive lock")
	}
}

// A tiny empty repository may finish check before the test can stop its
// process. Seed a disposable native snapshot and throttle actual pack reads.
func seedLockFixture(t *testing.T, ctx context.Context, repo *repository) {
	t.Helper()
	dir := privateDir(t)
	data := make([]byte, 4<<20)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "seed"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.run(ctx, nil, "backup", "--tag", "lock-fixture", dir); err != nil {
		t.Fatal(err)
	}
}

func TestScheduledBackupPreservesActiveAndStaleResticLocks(t *testing.T) {
	requireIntegrationRestic(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	service := serviceFixture(t)
	dir := privateDir(t)
	if err := os.WriteFile(filepath.Join(dir, "fixture.txt"), []byte("lock recovery"), 0600); err != nil {
		t.Fatal(err)
	}
	source, err := service.Create(ctx, CreateSource{Name: "Lock fixture", Kind: "local", Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	job := createTestBackupJob(t, service, ctx, source, PrimaryStorageID)
	seedLockFixture(t, ctx, service.repo)
	holder := service.repo.command(ctx, nil, "check", "--read-data", "--limit-download", "256")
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
	waitForResticLock(t, service.repo)
	if err = holder.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	if err = service.Manual(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if ran, err := service.scheduler.RunDue(ctx); !ran || !errors.Is(err, errResticRepositoryLocked) {
		t.Fatalf("a live lock must not be removed by an attempted backup: ran=%v err=%v", ran, err)
	}
	runs, err := service.RecentRuns(ctx)
	if err != nil || len(runs) != 1 || runs[0].FailureCode != "restic_repository_locked" || runs[0].SnapshotID != "" ||
		runs[0].OperationState != "waiting" || runs[0].NextRetry == nil {
		t.Fatalf("unexpected journal result for a live lock: %#v %v", runs, err)
	}

	check, err := service.QueueRepositoryCheck(ctx, PrimaryStorageID, "metadata")
	if err != nil {
		t.Fatal(err)
	}
	service.executeVerification(ctx, check)
	waiting := waitVerification(t, service, check.ID, func(state string) bool { return state == "queued" })
	if waiting.Attempts != 1 || waiting.NextAttemptAt == nil || !strings.Contains(waiting.Detail, "заблокирован") {
		t.Fatalf("maintenance did not queue a clear lock retry: %+v", waiting)
	}
	if err = holder.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("live Restic lock holder was touched: %v", err)
	}
	waitForResticLock(t, service.repo)

	// An uncatchable termination leaves a real stale Restic lock on disk.
	if err = holder.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = holder.Wait()
	waitForResticLock(t, service.repo)

	// The queued check retries after the dead process left its stale lock and
	// removes only that stale lock through standard Restic unlock.
	service.executeVerification(ctx, waiting)
	done := waitVerification(t, service, check.ID, terminalVerification)
	if done.State != "passed" || !strings.Contains(done.Notes, "Автоматически снята устаревшая блокировка Restic") {
		t.Fatalf("the queued check did not recover after safe stale unlock: %+v", done)
	}

	// Leave another stale lock and verify the waiting backup retry recovers too.
	seedLockFixture(t, ctx, service.repo)
	second := service.repo.command(ctx, nil, "check", "--read-data", "--limit-download", "256")
	ready = observeCheckLock(t, second)
	if err = second.Start(); err != nil {
		t.Fatal(err)
	}
	waitCheckReady(t, ready)
	waitForResticLock(t, service.repo)
	if err = second.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = second.Wait()
	waitForResticLock(t, service.repo)
	if _, err = service.catalog.DB.ExecContext(ctx, `UPDATE backup_operations SET ready_unix=1 WHERE state='waiting'`); err != nil {
		t.Fatal(err)
	}
	if ran, err := service.scheduler.RunDue(ctx); !ran || err != nil {
		t.Fatalf("waiting backup did not recover after safe stale unlock: ran=%v err=%v", ran, err)
	}
	snapshots, err := service.ListSnapshots(ctx, source.ID)
	if err != nil || len(snapshots) != 1 {
		t.Fatalf("expected one verified snapshot, got %#v %v", snapshots, err)
	}
	allRuns, err := service.RecentRuns(ctx)
	if err != nil || len(allRuns) < 2 {
		t.Fatalf("backup retry run missing: %#v %v", allRuns, err)
	}
	var notes string
	if err = service.catalog.DB.QueryRowContext(ctx, `SELECT notes FROM schedule_runs WHERE state='completed' ORDER BY started_at DESC LIMIT 1`).Scan(&notes); err != nil ||
		!strings.Contains(notes, "Автоматически снята устаревшая блокировка Restic") {
		t.Fatalf("backup retry unlock was not recorded in details: %q %v", notes, err)
	}
}

func TestResticCancellationReleasesLock(t *testing.T) {
	requireIntegrationRestic(t)
	service := serviceFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seedLockFixture(t, ctx, service.repo)
	check := service.repo.command(ctx, nil, "check", "--read-data", "--limit-download", "256")
	ready := observeCheckLock(t, check)
	if err := check.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if check.ProcessState == nil {
			_ = check.Process.Kill()
			_ = check.Wait()
		}
	}()
	waitCheckReady(t, ready)
	waitForResticLock(t, service.repo)
	cancel()
	if err := check.Wait(); err == nil {
		t.Fatal("expected Restic to be interrupted")
	}
	entries, err := os.ReadDir(filepath.Join(service.repo.path, "locks"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("Restic should release the lock on cancellation: %v %v", entries, err)
	}
}

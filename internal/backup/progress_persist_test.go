package backup

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/mirivlad/BackupHub/internal/catalog"
	"github.com/mirivlad/BackupHub/internal/domain"
)

func progressTestCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	c, err := catalog.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestProgressSinkContentionKeepsHotPathFastAndPersistsFinal(t *testing.T) {
	c := progressTestCatalog(t)
	for _, statement := range []string{
		"INSERT INTO schedule_runs(id,schedule_id,state,started_at) VALUES('run-a','job-a','capturing','2027-01-01T00:00:00Z')",
		"INSERT INTO schedule_runs(id,schedule_id,state,started_at) VALUES('run-b','job-b','capturing','2027-01-01T00:00:00Z')",
	} {
		if _, err := c.DB.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	// Occupy the catalog's single connection so every progress write must wait
	// or time out, simulating real SQLite contention during a backup.
	tx, err := c.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec("UPDATE schedule_runs SET state=state WHERE id='run-a'"); err != nil {
		t.Fatal(err)
	}
	sinkA, sinkB := newProgressSink(c.DB, "run-a"), newProgressSink(c.DB, "run-b")
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	a := newProgressTrackerAt(sinkA.submit, clock)
	b := newProgressTrackerAt(sinkB.submit, clock)
	ctxA, ctxB := progressContext(a), progressContext(b)
	noteProgressSource(ctxA, "sftp", "staging")
	noteReadStart(ctxA, "Получение данных SFTP")
	noteProgressSource(ctxB, "smb", "direct")
	noteReadSkipped(ctxB, "direct")
	notePhaseStart(ctxB, "restic", "")

	started := time.Now()
	for i := 0; i < 2000; i++ {
		now = now.Add(5 * time.Millisecond)
		noteCapturePath(ctxA, "large/file.bin")
		noteCaptureBytes(ctxA, 262144)
	}
	a.finish(nil, false)
	b.finish(nil, false)
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("hot path blocked on contended SQLite: %s", elapsed)
	}
	// Hold the transaction beyond the bounded write timeout so at least one
	// asynchronous write fails and must retain the dirty/latest snapshot.
	time.Sleep(progressSinkWriteTimeout + 150*time.Millisecond)
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	sinkA.waitFinal(2 * time.Second)
	sinkB.waitFinal(2 * time.Second)
	readFinal := func(runID string) domain.BackupProgress {
		t.Helper()
		var raw string
		if err = c.DB.QueryRow("SELECT progress_json FROM schedule_runs WHERE id=?", runID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var progress domain.BackupProgress
		if raw == "" || json.Unmarshal([]byte(raw), &progress) != nil {
			t.Fatalf("final progress missing or invalid for %s: %q", runID, raw)
		}
		return progress
	}
	finalA, finalB := readFinal("run-a"), readFinal("run-b")
	if !finalA.Final || finalA.Outcome != "completed" || !finalB.Final || finalB.Outcome != "completed" {
		t.Fatalf("final snapshots not persisted: A=%+v B=%+v", finalA, finalB)
	}
	readA := phaseByKey(finalA, "read")
	if readA.Bytes != 2000*262144 || readA.CurrentPath != "large/file.bin" {
		t.Fatalf("dirty capture counters lost under contention: %+v", readA)
	}
	if finalA.Transport != "staging" || finalB.Transport != "direct" {
		t.Fatalf("parallel sinks mixed snapshots: A=%+v B=%+v", finalA, finalB)
	}
	// After finalization no live speed/ETA remains even for completed phases.
	for _, phase := range finalA.Phases {
		if phase.SpeedBPS != 0 || phase.ETASeconds != nil {
			t.Fatalf("persisted final phase still has live speed/ETA: %+v", phase)
		}
	}
}

func TestProgressSinkWritesFinalAfterSchedulerFinishedAt(t *testing.T) {
	c := progressTestCatalog(t)
	if _, err := c.DB.Exec("INSERT INTO schedule_runs(id,schedule_id,state,started_at,finished_at) VALUES('run-done','job-done','completed','2027-01-01T00:00:00Z','2027-01-01T00:00:01Z')"); err != nil {
		t.Fatal(err)
	}
	sink := newProgressSink(c.DB, "run-done")
	progress := domain.BackupProgress{Version: domain.ProgressVersion, Final: true, Outcome: "completed",
		UpdatedAt: time.Now().UTC(), Phases: []domain.ProgressPhase{{Key: "prepare", State: domain.ProgressDone}}}
	sink.submit(progress)
	sink.waitFinal(progressFinalWait)
	var raw string
	if err := c.DB.QueryRow("SELECT progress_json FROM schedule_runs WHERE id='run-done'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if parsed := domain.ParseProgress(raw); parsed == nil || !parsed.Final || parsed.Outcome != "completed" {
		t.Fatalf("final progress was dropped after finished_at: %q", raw)
	}
}

func TestProgressSinkSubmitDoesNotBlockWhileWritesRetry(t *testing.T) {
	c := progressTestCatalog(t)
	if _, err := c.DB.Exec("INSERT INTO schedule_runs(id,schedule_id,state,started_at) VALUES('run-retry','job-r','capturing','2027-01-01T00:00:00Z')"); err != nil {
		t.Fatal(err)
	}
	tx, err := c.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec("UPDATE schedule_runs SET state=state WHERE id='run-retry'"); err != nil {
		t.Fatal(err)
	}
	sink := newProgressSink(c.DB, "run-retry")
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	tracker := newProgressTrackerAt(sink.submit, clock)
	ctx := progressContext(tracker)
	noteProgressSource(ctx, "local", "local")
	time.Sleep(progressSinkWriteTimeout + 100*time.Millisecond)
	// The first write timed out, but new submissions still return immediately
	// and the latest dirty snapshot is retained for retry.
	started := time.Now()
	for i := 0; i < 100; i++ {
		now = now.Add(time.Second)
		noteCaptureBytes(ctx, 10)
	}
	if elapsed := time.Since(started); elapsed > 200*time.Millisecond {
		t.Fatalf("submissions blocked during DB retry: %s", elapsed)
	}
	tracker.finish(nil, false)
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	sink.waitFinal(2 * time.Second)
	var raw string
	if err = c.DB.QueryRow("SELECT progress_json FROM schedule_runs WHERE id='run-retry'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	progress := domain.ParseProgress(raw)
	if progress == nil || !progress.Final || phaseByKey(*progress, "read").Bytes != 1000 {
		t.Fatalf("final retried snapshot lost latest counters: %q", raw)
	}
}

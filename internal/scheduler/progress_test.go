package scheduler

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/mirivlad/BackupHub/internal/domain"
)

func TestPendingFinishAtomicallyFinalizesProgress(t *testing.T) {
	c, cleanup := fixture(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	s := New(c, executorFunc(fullExecution))
	s.now = func() time.Time { return now }
	if err := s.Add(ctx, Task{ID: "schedule-1", DatasetID: "dataset-1", Kind: "backup", Interval: time.Hour, Enabled: true, NextRun: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	run, err := s.ClaimDue(ctx)
	if run == nil || err != nil {
		t.Fatalf("claim: run=%v err=%v", run != nil, err)
	}
	var runID, operationID string
	if err = c.DB.QueryRow("SELECT active_run_id FROM schedule_entries WHERE id='schedule-1'").Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if err = c.DB.QueryRow("SELECT operation_id FROM schedule_runs WHERE id=?", runID).Scan(&operationID); err != nil {
		t.Fatal(err)
	}
	eta := int64(5)
	raw, _ := json.Marshal(domain.BackupProgress{
		Version: domain.ProgressVersion, Outcome: "failed", UpdatedAt: now,
		Phases: []domain.ProgressPhase{{Key: "restic", State: domain.ProgressRunning, Bytes: 77, Files: 1, SpeedBPS: 100, ETASeconds: &eta}},
	})
	if _, err = c.DB.Exec("UPDATE schedule_runs SET progress_json=? WHERE id=?", string(raw), runID); err != nil {
		t.Fatal(err)
	}
	task := Task{ID: "schedule-1", DatasetID: "dataset-1", Kind: "backup", Interval: time.Hour, NextRun: now.Add(-time.Minute),
		RunID: runID, OperationID: operationID, Attempt: 1, StartedAt: now}
	s.pendingFinishes.Store(runID, pendingFinish{task: task, stage: domain.JobVerifying, state: domain.JobCompleted, finishedAt: now})
	if retry := s.FlushFinishes(ctx); retry {
		t.Fatal("pending finish was not committed")
	}
	var state string
	var progressRaw string
	if err = c.DB.QueryRow("SELECT state,progress_json FROM schedule_runs WHERE id=?", runID).Scan(&state, &progressRaw); err != nil {
		t.Fatal(err)
	}
	if state != string(domain.JobCompleted) {
		t.Fatalf("run state=%s", state)
	}
	progress := domain.ParseProgress(progressRaw)
	if progress == nil || !progress.Final || progress.Outcome != "completed" || progress.Phases[0].State != domain.ProgressDone ||
		progress.Phases[0].Bytes != 77 || progress.Phases[0].SpeedBPS != 0 || progress.Phases[0].ETASeconds != nil {
		t.Fatalf("pending finish progress not atomically reconciled: %+v", progress)
	}
}

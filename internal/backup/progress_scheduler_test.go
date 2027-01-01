package backup

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/mirivlad/BackupHub/internal/catalog"
	"github.com/mirivlad/BackupHub/internal/domain"
	"github.com/mirivlad/BackupHub/internal/scheduler"
)

type testScheduleExecutor struct {
	execute func(context.Context, scheduler.Task, func(domain.JobState) error) error
}

func (e testScheduleExecutor) Execute(ctx context.Context, task scheduler.Task, report func(domain.JobState) error) error {
	return e.execute(ctx, task, report)
}

func newSchedulerProgressCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	c := progressTestCatalog(t)
	for _, statement := range []string{
		"INSERT INTO sources(id,kind,display_name,endpoint,settings_json,created_at) VALUES('source-1','local','Source','','{}','now')",
		"INSERT INTO datasets(id,source_id,display_name,locator) VALUES('dataset-1','source-1','Dataset','/tmp')",
	} {
		if _, err := c.DB.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func addSchedulerProgressTask(t *testing.T, s *scheduler.Scheduler) {
	t.Helper()
	if err := s.Add(context.Background(), scheduler.Task{ID: "job-1", DatasetID: "dataset-1", Kind: "backup", Interval: time.Hour, Enabled: true, NextRun: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
}

func latestRunID(t *testing.T, c *catalog.Catalog) string {
	t.Helper()
	var id string
	if err := c.DB.QueryRow("SELECT id FROM schedule_runs WHERE schedule_id='job-1' ORDER BY started_at DESC,id DESC LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func liveProgressJSON(t *testing.T, resticBytes uint64) string {
	t.Helper()
	now := time.Now().UTC()
	eta := int64(5)
	progress := domain.BackupProgress{
		Version: domain.ProgressVersion, Phase: "restic", UpdatedAt: now,
		Phases: []domain.ProgressPhase{
			{Key: "prepare", State: domain.ProgressDone},
			{Key: "read", State: domain.ProgressSkipped},
			{Key: "restic", State: domain.ProgressRunning, Bytes: resticBytes, Files: 1, SpeedBPS: 100, ETASeconds: &eta, CurrentPath: "file.bin"},
			{Key: "verify", State: domain.ProgressPending},
			{Key: "publish", State: domain.ProgressPending},
		},
	}
	raw, err := json.Marshal(progress)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func finalProgressJSON(t *testing.T, outcome string, bytes uint64) string {
	t.Helper()
	progress := domain.BackupProgress{
		Version: domain.ProgressVersion, Final: true, Outcome: outcome, UpdatedAt: time.Now().UTC(),
		Phases: []domain.ProgressPhase{
			{Key: "prepare", State: domain.ProgressDone},
			{Key: "read", State: domain.ProgressSkipped},
			{Key: "restic", State: domain.ProgressFailed, Bytes: bytes, Files: 2},
			{Key: "verify", State: domain.ProgressPending},
			{Key: "publish", State: domain.ProgressPending},
		},
	}
	raw, err := json.Marshal(progress)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func readRunProgress(t *testing.T, c *catalog.Catalog, runID string) domain.BackupProgress {
	t.Helper()
	var raw string
	if err := c.DB.QueryRow("SELECT COALESCE(progress_json,'') FROM schedule_runs WHERE id=?", runID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	progress := domain.ParseProgress(raw)
	if progress == nil {
		t.Fatalf("progress missing or invalid for %s: %q", runID, raw)
	}
	return *progress
}

func assertFinalProgress(t *testing.T, progress domain.BackupProgress, outcome string) {
	t.Helper()
	if !progress.Final || progress.Outcome != outcome {
		t.Fatalf("progress final/outcome = %v/%q, want true/%q: %+v", progress.Final, progress.Outcome, outcome, progress)
	}
	for _, phase := range progress.Phases {
		if phase.SpeedBPS != 0 || phase.ETASeconds != nil || phase.State == domain.ProgressRunning {
			t.Fatalf("final progress kept live phase: %+v", phase)
		}
	}
}

func TestSchedulerFinishAtomicallyFinalizesLiveProgress(t *testing.T) {
	cases := []struct {
		name        string
		wantState   domain.JobState
		wantOutcome string
		lateOutcome string
		execute     func(context.Context, context.CancelFunc, func(domain.JobState) error) error
	}{
		{name: "completed", wantState: domain.JobCompleted, wantOutcome: "completed", lateOutcome: "failed",
			execute: func(ctx context.Context, cancel context.CancelFunc, report func(domain.JobState) error) error {
				for _, state := range []domain.JobState{domain.JobPreparing, domain.JobCapturing, domain.JobCommitting, domain.JobVerifying} {
					if err := report(state); err != nil {
						return err
					}
				}
				return nil
			}},
		{name: "failed", wantState: domain.JobFailed, wantOutcome: "failed", lateOutcome: "completed",
			execute: func(ctx context.Context, cancel context.CancelFunc, report func(domain.JobState) error) error {
				if err := report(domain.JobPreparing); err != nil {
					return err
				}
				return errors.New("fixture execution failure")
			}},
		{name: "interrupted", wantState: domain.JobInterrupted, wantOutcome: "interrupted", lateOutcome: "failed",
			execute: func(ctx context.Context, cancel context.CancelFunc, report func(domain.JobState) error) error {
				if err := report(domain.JobPreparing); err != nil {
					return err
				}
				cancel()
				return context.Canceled
			}},
		{name: "waiting retry", wantState: domain.JobWaiting, wantOutcome: "failed", lateOutcome: "completed",
			execute: func(ctx context.Context, cancel context.CancelFunc, report func(domain.JobState) error) error {
				// executeClaim already reported preflight; source_unavailable
				// keeps the attempt waiting_for_source with a terminal run row.
				return scheduler.ErrSourceUnavailable
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newSchedulerProgressCatalog(t)
			var sink *progressSink
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := scheduler.New(c, testScheduleExecutor{execute: func(execCtx context.Context, task scheduler.Task, report func(domain.JobState) error) error {
				sink = newProgressSink(c.DB, task.RunID)
				if err := sink.write(liveProgressJSON(t, 123)); err != nil {
					return err
				}
				return tc.execute(execCtx, cancel, report)
			}})
			addSchedulerProgressTask(t, s)
			ran, runErr := s.RunDue(ctx)
			if !ran {
				t.Fatalf("task did not run: %v", runErr)
			}
			runID := latestRunID(t, c)
			var state string
			var finished *string
			if err := c.DB.QueryRow("SELECT state,finished_at FROM schedule_runs WHERE id=?", runID).Scan(&state, &finished); err != nil {
				t.Fatal(err)
			}
			if domain.JobState(state) != tc.wantState || finished == nil {
				t.Fatalf("run state=%s finished=%v want=%s err=%v", state, finished, tc.wantState, runErr)
			}
			progress := readRunProgress(t, c, runID)
			assertFinalProgress(t, progress, tc.wantOutcome)
			if phaseByKey(progress, "restic").Bytes != 123 {
				t.Fatalf("scheduler finalize lost live counters: %+v", progress)
			}
			// Late live write on a terminal row must never return it to nonfinal.
			if err := sink.write(liveProgressJSON(t, 456)); err != nil {
				t.Fatal(err)
			}
			progress = readRunProgress(t, c, runID)
			assertFinalProgress(t, progress, tc.wantOutcome)
			// Late contradictory executor final may supplement counters, but
			// the scheduler's durable outcome stays authoritative.
			if err := sink.write(finalProgressJSON(t, tc.lateOutcome, 789)); err != nil {
				t.Fatal(err)
			}
			progress = readRunProgress(t, c, runID)
			assertFinalProgress(t, progress, tc.wantOutcome)
			if got := phaseByKey(progress, "restic").Bytes; got != 789 {
				t.Fatalf("late final counters were not absorbed: %d", got)
			}
		})
	}
}

func TestSchedulerAndSinkUnderSQLiteContention(t *testing.T) {
	c := newSchedulerProgressCatalog(t)
	inside := make(chan struct{})
	locked := make(chan struct{})
	type captured struct {
		sink    *progressSink
		tracker *attemptProgress
		now     *time.Time
	}
	var got captured
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	s := scheduler.New(c, testScheduleExecutor{execute: func(ctx context.Context, task scheduler.Task, report func(domain.JobState) error) error {
		for _, state := range []domain.JobState{domain.JobPreparing, domain.JobCapturing, domain.JobCommitting, domain.JobVerifying} {
			if err := report(state); err != nil {
				return err
			}
		}
		close(inside)
		<-locked
		sink := newProgressSink(c.DB, task.RunID)
		clock := func() time.Time { return now }
		tracker := newProgressTrackerAt(sink.submit, clock)
		progressCtx := progressContext(tracker)
		noteProgressSource(progressCtx, "sftp", "direct")
		noteReadSkipped(progressCtx, "direct")
		notePhaseStart(progressCtx, "restic", "")
		now = now.Add(5 * time.Second)
		noteResticStatus(progressCtx, "/source", 3, 1536, 10, 10000, []string{"/source/a"}, true)
		got = captured{sink: sink, tracker: tracker, now: &now}
		return nil
	}})
	addSchedulerProgressTask(t, s)
	result := make(chan error, 1)
	go func() {
		_, err := s.RunDue(context.Background())
		result <- err
	}()
	select {
	case <-inside:
	case <-time.After(5 * time.Second):
		t.Fatal("executor not reached")
	}
	// Hold the single SQLite connection across scheduler finishAttempt and
	// sink writes; both must reconcile after release without deadlock.
	tx, err := c.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec("UPDATE schedule_runs SET state=state WHERE schedule_id='job-1'"); err != nil {
		t.Fatal(err)
	}
	close(locked)
	time.Sleep(60 * time.Millisecond)
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-result:
		if err != nil {
			t.Fatalf("contended scheduler run failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("scheduler deadlocked under contention")
	}
	runID := latestRunID(t, c)
	deadline := time.Now().Add(3 * time.Second)
	var progress domain.BackupProgress
	for {
		var raw string
		if err = c.DB.QueryRow("SELECT COALESCE(progress_json,'') FROM schedule_runs WHERE id=?", runID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if parsed := domain.ParseProgress(raw); parsed != nil && parsed.Final && phaseByKey(*parsed, "restic").Bytes == 1536 {
			progress = *parsed
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("progress not reconciled after contention: %q", raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
	assertFinalProgress(t, progress, "completed")
	// Stop the still-running worker cleanly with a late final; durable outcome
	// remains completed and the worker exits.
	got.tracker.finish(nil, false)
	got.sink.waitFinal(2 * time.Second)
	progress = readRunProgress(t, c, runID)
	assertFinalProgress(t, progress, "completed")
}

func TestRecoveryRepairsTerminalRowsWithNonfinalOrWrongOutcome(t *testing.T) {
	c := progressTestCatalog(t)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := c.DB.Exec(`INSERT INTO schedule_runs(id,schedule_id,state,started_at,finished_at,progress_json) VALUES
		('terminal-live','job-a','completed','2027-01-01T00:00:00Z',?,?),
		('terminal-wrong','job-b','interrupted','2027-01-01T00:00:00Z',?,?)`,
		now, liveProgressJSON(t, 55), now, finalProgressJSON(t, "completed", 66)); err != nil {
		t.Fatal(err)
	}
	s := scheduler.New(c, nil)
	if _, err := s.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	completed := readRunProgress(t, c, "terminal-live")
	assertFinalProgress(t, completed, "completed")
	if phaseByKey(completed, "restic").Bytes != 55 {
		t.Fatalf("terminal live progress counters lost: %+v", completed)
	}
	interrupted := readRunProgress(t, c, "terminal-wrong")
	assertFinalProgress(t, interrupted, "interrupted")
	if phaseByKey(interrupted, "restic").Bytes != 66 {
		t.Fatalf("terminal wrong outcome counters lost: %+v", interrupted)
	}
}

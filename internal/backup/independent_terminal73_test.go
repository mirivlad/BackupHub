package backup

import (
	"encoding/json"
	"github.com/mirivlad/BackupHub/internal/domain"
	"testing"
	"time"
)

func TestIndependent73DelayedLiveWriteCannotLeaveTerminalRunNonfinal(t *testing.T) {
	c := progressTestCatalog(t)
	if _, err := c.DB.Exec(`INSERT INTO schedule_runs(id,schedule_id,state,started_at,finished_at) VALUES('run-final','job-a','completed','2027-01-01T00:00:00Z','2027-01-01T00:00:30Z')`); err != nil {
		t.Fatal(err)
	}
	// The asynchronous worker may persist an already in-flight live snapshot after scheduler commit and before final retry.
	p := domain.BackupProgress{Version: domain.ProgressVersion, UpdatedAt: time.Now().UTC(), Phases: []domain.ProgressPhase{{Key: "restic", State: domain.ProgressRunning}}}
	raw, _ := json.Marshal(p)
	if err := newProgressSink(c.DB, "run-final").write(string(raw)); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := c.DB.QueryRow(`SELECT progress_json FROM schedule_runs WHERE id='run-final'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if q := domain.ParseProgress(got); q != nil && !q.Final {
		t.Fatalf("terminal run persisted live progress after worker write: %+v", q)
	}
}
func TestIndependent73LateExecutorFinalMustRespectDurableRunOutcome(t *testing.T) {
	c := progressTestCatalog(t)
	if _, err := c.DB.Exec(`INSERT INTO schedule_runs(id,schedule_id,state,started_at,finished_at) VALUES('run-final','job-a','interrupted','2027-01-01T00:00:00Z','2027-01-01T00:00:30Z')`); err != nil {
		t.Fatal(err)
	}
	p := domain.BackupProgress{Version: domain.ProgressVersion, Final: true, Outcome: "failed", UpdatedAt: time.Now().UTC(), Phases: []domain.ProgressPhase{{Key: "restic", State: domain.ProgressFailed}}}
	raw, _ := json.Marshal(p)
	if err := newProgressSink(c.DB, "run-final").write(string(raw)); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := c.DB.QueryRow(`SELECT progress_json FROM schedule_runs WHERE id='run-final'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if q := domain.ParseProgress(got); q != nil && q.Outcome != "interrupted" {
		t.Fatalf("durable interruption overwritten by executor outcome: %+v", q)
	}
}

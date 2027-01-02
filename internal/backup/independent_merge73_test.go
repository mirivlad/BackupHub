package backup

import (
	"encoding/json"
	"github.com/mirivlad/BackupHub/internal/domain"
	"testing"
	"time"
)

func TestIndependent73LateFinalCountersAndPercentAgree(t *testing.T) {
	c := progressTestCatalog(t)
	total := uint64(100)
	half := 0.5
	full := 1.0
	now := time.Now().UTC()
	base := domain.BackupProgress{Version: domain.ProgressVersion, Final: true, Outcome: "completed", UpdatedAt: now, Phases: []domain.ProgressPhase{{Key: "restic", State: domain.ProgressDone, Bytes: 50, TotalBytes: &total, Percent: &half}}}
	raw, _ := json.Marshal(base)
	if _, err := c.DB.Exec(`INSERT INTO schedule_runs(id,schedule_id,state,started_at,finished_at,progress_json) VALUES('run-final','job-a','completed','2027-01-01T00:00:00Z','2027-01-01T00:00:30Z',?)`, string(raw)); err != nil {
		t.Fatal(err)
	}
	incoming := base
	incoming.UpdatedAt = now.Add(time.Second)
	incoming.Phases = []domain.ProgressPhase{{Key: "restic", State: domain.ProgressDone, Bytes: 100, TotalBytes: &total, Percent: &full}}
	raw, _ = json.Marshal(incoming)
	if err := newProgressSink(c.DB, "run-final").write(string(raw)); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := c.DB.QueryRow(`SELECT progress_json FROM schedule_runs WHERE id='run-final'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	q := domain.ParseProgress(got)
	if q == nil || q.Phases[0].Bytes != 100 || q.Phases[0].Percent == nil || *q.Phases[0].Percent != 1 {
		t.Fatalf("final counters and percent disagree: %s", got)
	}
}

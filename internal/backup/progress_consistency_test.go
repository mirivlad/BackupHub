package backup

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/mirivlad/BackupHub/internal/domain"
)

func testUintPtr(v uint64) *uint64    { return &v }
func testFloatPtr(v float64) *float64 { return &v }

func assertProgressPhase(t *testing.T, progress domain.BackupProgress, key string, state domain.ProgressState, bytes, files uint64, totalBytes, totalFiles *uint64, percent *float64) {
	t.Helper()
	phase := phaseByKey(progress, key)
	if phase.State != state || phase.Bytes != bytes || phase.Files != files {
		t.Fatalf("%s phase = %+v, want state=%s bytes=%d files=%d", key, phase, state, bytes, files)
	}
	valueUint := func(p *uint64) any {
		if p == nil {
			return nil
		}
		return *p
	}
	valueFloat := func(p *float64) any {
		if p == nil {
			return nil
		}
		return *p
	}
	if totalBytes == nil {
		if phase.TotalBytes != nil {
			t.Fatalf("%s total_bytes = %d, want nil", key, *phase.TotalBytes)
		}
	} else if phase.TotalBytes == nil || *phase.TotalBytes != *totalBytes {
		t.Fatalf("%s total_bytes = %v, want %d", key, valueUint(phase.TotalBytes), *totalBytes)
	}
	if totalFiles == nil {
		if phase.TotalFiles != nil {
			t.Fatalf("%s total_files = %d, want nil", key, *phase.TotalFiles)
		}
	} else if phase.TotalFiles == nil || *phase.TotalFiles != *totalFiles {
		t.Fatalf("%s total_files = %v, want %d", key, valueUint(phase.TotalFiles), *totalFiles)
	}
	if percent == nil {
		if phase.Percent != nil {
			t.Fatalf("%s percent = %v, want nil", key, *phase.Percent)
		}
	} else if phase.Percent == nil || *phase.Percent != *percent {
		t.Fatalf("%s percent = %v, want %v", key, valueFloat(phase.Percent), *percent)
	}
	if phase.SpeedBPS != 0 || phase.ETASeconds != nil {
		t.Fatalf("%s kept live metrics: %+v", key, phase)
	}
}

func TestProgressSinkMergeInvariantsAcrossTerminalOutcomesAndOrder(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	base := func(state, outcome string, updated time.Time, phases ...domain.ProgressPhase) domain.BackupProgress {
		return domain.BackupProgress{Version: domain.ProgressVersion, Final: true, Outcome: outcome, UpdatedAt: updated, Phases: phases}
	}
	live := func(updated time.Time, phases ...domain.ProgressPhase) domain.BackupProgress {
		return domain.BackupProgress{Version: domain.ProgressVersion, UpdatedAt: updated, Phases: phases}
	}
	eta := int64(5)
	cases := []struct {
		name     string
		state    string
		existing domain.BackupProgress
		incoming domain.BackupProgress
		check    func(*testing.T, domain.BackupProgress)
	}{
		{
			name:  "late final newer total and percent agree",
			state: "completed",
			existing: base("completed", "completed", t0,
				domain.ProgressPhase{Key: "prepare", State: domain.ProgressDone},
				domain.ProgressPhase{Key: "read", State: domain.ProgressSkipped},
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 50, Files: 2, TotalBytes: testUintPtr(100), TotalFiles: testUintPtr(10), Percent: testFloatPtr(0.5)},
				domain.ProgressPhase{Key: "publish", State: domain.ProgressPending},
			),
			incoming: base("completed", "completed", t0.Add(time.Second),
				domain.ProgressPhase{Key: "prepare", State: domain.ProgressDone},
				domain.ProgressPhase{Key: "read", State: domain.ProgressSkipped},
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 100, Files: 5, TotalBytes: testUintPtr(100), TotalFiles: testUintPtr(10), Percent: testFloatPtr(0.2)},
				domain.ProgressPhase{Key: "publish", State: domain.ProgressPending},
			),
			check: func(t *testing.T, got domain.BackupProgress) {
				if !got.Final || got.Outcome != "completed" {
					t.Fatalf("final/outcome = %v/%q", got.Final, got.Outcome)
				}
				assertProgressPhase(t, got, "prepare", domain.ProgressDone, 0, 0, nil, nil, nil)
				assertProgressPhase(t, got, "read", domain.ProgressSkipped, 0, 0, nil, nil, nil)
				assertProgressPhase(t, got, "restic", domain.ProgressDone, 100, 5, testUintPtr(100), testUintPtr(10), testFloatPtr(1))
				assertProgressPhase(t, got, "publish", domain.ProgressPending, 0, 0, nil, nil, nil)
			},
		},
		{
			name:  "late final newer changed total recalculates percent",
			state: "completed",
			existing: base("completed", "completed", t0,
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 50, TotalBytes: testUintPtr(100), Percent: testFloatPtr(0.5)},
			),
			incoming: base("completed", "completed", t0.Add(time.Second),
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 150, TotalBytes: testUintPtr(200), Percent: testFloatPtr(0.5)},
			),
			check: func(t *testing.T, got domain.BackupProgress) {
				assertProgressPhase(t, got, "restic", domain.ProgressDone, 150, 0, testUintPtr(200), nil, testFloatPtr(0.75))
			},
		},
		{
			name:  "late final newer unknown total clears stale total and percent",
			state: "completed",
			existing: base("completed", "completed", t0,
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 50, TotalBytes: testUintPtr(100), TotalFiles: testUintPtr(5), Percent: testFloatPtr(0.5)},
			),
			incoming: base("completed", "completed", t0.Add(time.Second),
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 100, Percent: testFloatPtr(0.5)},
			),
			check: func(t *testing.T, got domain.BackupProgress) {
				assertProgressPhase(t, got, "restic", domain.ProgressDone, 100, 0, nil, nil, nil)
			},
		},
		{
			name:  "late final newer zero total is invalid and cleared",
			state: "completed",
			existing: base("completed", "completed", t0,
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 50, TotalBytes: testUintPtr(100), Percent: testFloatPtr(0.5)},
			),
			incoming: base("completed", "completed", t0.Add(time.Second),
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 100, TotalBytes: testUintPtr(0), Percent: testFloatPtr(0.9)},
			),
			check: func(t *testing.T, got domain.BackupProgress) {
				assertProgressPhase(t, got, "restic", domain.ProgressDone, 100, 0, nil, nil, nil)
			},
		},
		{
			name:  "older snapshot cannot replace authoritative newer total",
			state: "completed",
			existing: base("completed", "completed", t0.Add(time.Second),
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 50, TotalBytes: testUintPtr(100), Percent: testFloatPtr(0.5)},
			),
			incoming: base("completed", "completed", t0,
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 40, TotalBytes: testUintPtr(200), Percent: testFloatPtr(0.2)},
			),
			check: func(t *testing.T, got domain.BackupProgress) {
				assertProgressPhase(t, got, "restic", domain.ProgressDone, 50, 0, testUintPtr(100), nil, testFloatPtr(0.5))
			},
		},
		{
			name:  "older snapshot fills missing total and counters stay monotonic",
			state: "completed",
			existing: base("completed", "completed", t0.Add(time.Second),
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 100, Files: 3},
			),
			incoming: base("completed", "completed", t0,
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 80, Files: 2, TotalBytes: testUintPtr(200), TotalFiles: testUintPtr(8), Percent: testFloatPtr(0.4)},
			),
			check: func(t *testing.T, got domain.BackupProgress) {
				assertProgressPhase(t, got, "restic", domain.ProgressDone, 100, 3, testUintPtr(200), testUintPtr(8), testFloatPtr(0.5))
			},
		},
		{
			name:  "file total derives percent when byte total unknown",
			state: "failed",
			existing: base("failed", "failed", t0,
				domain.ProgressPhase{Key: "verify", State: domain.ProgressFailed, Files: 2, TotalFiles: testUintPtr(10), Percent: testFloatPtr(0.1)},
			),
			incoming: base("failed", "failed", t0.Add(time.Second),
				domain.ProgressPhase{Key: "verify", State: domain.ProgressDone, Files: 5, TotalFiles: testUintPtr(10), Percent: testFloatPtr(0.9)},
			),
			check: func(t *testing.T, got domain.BackupProgress) {
				if !got.Final || got.Outcome != "failed" {
					t.Fatalf("final/outcome = %v/%q", got.Final, got.Outcome)
				}
				assertProgressPhase(t, got, "verify", domain.ProgressFailed, 0, 5, nil, testUintPtr(10), testFloatPtr(0.5))
			},
		},
		{
			name:  "late live older cannot regress terminal progress",
			state: "completed",
			existing: base("completed", "completed", t0.Add(time.Second),
				domain.ProgressPhase{Key: "prepare", State: domain.ProgressDone},
				domain.ProgressPhase{Key: "read", State: domain.ProgressSkipped},
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 100, Files: 4, TotalBytes: testUintPtr(100), Percent: testFloatPtr(1)},
			),
			incoming: live(t0,
				domain.ProgressPhase{Key: "prepare", State: domain.ProgressDone},
				domain.ProgressPhase{Key: "read", State: domain.ProgressSkipped},
				domain.ProgressPhase{Key: "restic", State: domain.ProgressRunning, Bytes: 80, Files: 3, TotalBytes: testUintPtr(50), Percent: testFloatPtr(1), SpeedBPS: 200, ETASeconds: &eta},
			),
			check: func(t *testing.T, got domain.BackupProgress) {
				if !got.Final || got.Outcome != "completed" {
					t.Fatalf("late live changed final/outcome: %v/%q", got.Final, got.Outcome)
				}
				assertProgressPhase(t, got, "restic", domain.ProgressDone, 100, 4, testUintPtr(100), nil, testFloatPtr(1))
			},
		},
		{
			name:  "late live newer cannot resurrect terminal phase and clears unknown total",
			state: "completed",
			existing: base("completed", "completed", t0,
				domain.ProgressPhase{Key: "read", State: domain.ProgressSkipped},
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 100, TotalBytes: testUintPtr(100), Percent: testFloatPtr(1)},
			),
			incoming: live(t0.Add(2*time.Second),
				domain.ProgressPhase{Key: "read", State: domain.ProgressSkipped},
				domain.ProgressPhase{Key: "restic", State: domain.ProgressRunning, Bytes: 120, SpeedBPS: 200, ETASeconds: &eta},
			),
			check: func(t *testing.T, got domain.BackupProgress) {
				if !got.Final || got.Outcome != "completed" {
					t.Fatalf("late live changed final/outcome: %v/%q", got.Final, got.Outcome)
				}
				assertProgressPhase(t, got, "read", domain.ProgressSkipped, 0, 0, nil, nil, nil)
				assertProgressPhase(t, got, "restic", domain.ProgressDone, 120, 0, nil, nil, nil)
			},
		},
		{
			name:  "interrupted terminal preserves earlier done and skipped phases after late final",
			state: "interrupted",
			existing: domain.BackupProgress{Version: domain.ProgressVersion, UpdatedAt: t0, Phases: []domain.ProgressPhase{
				{Key: "prepare", State: domain.ProgressDone},
				{Key: "read", State: domain.ProgressDone, Bytes: 40, Files: 1},
				{Key: "restic", State: domain.ProgressRunning, Bytes: 10},
			}},
			incoming: base("completed", "completed", t0.Add(time.Second),
				domain.ProgressPhase{Key: "prepare", State: domain.ProgressDone},
				domain.ProgressPhase{Key: "read", State: domain.ProgressDone, Bytes: 50, Files: 2},
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 20},
				domain.ProgressPhase{Key: "publish", State: domain.ProgressSkipped},
			),
			check: func(t *testing.T, got domain.BackupProgress) {
				if !got.Final || got.Outcome != "interrupted" {
					t.Fatalf("final/outcome = %v/%q", got.Final, got.Outcome)
				}
				assertProgressPhase(t, got, "prepare", domain.ProgressDone, 0, 0, nil, nil, nil)
				assertProgressPhase(t, got, "read", domain.ProgressDone, 50, 2, nil, nil, nil)
				assertProgressPhase(t, got, "restic", domain.ProgressInterrupted, 20, 0, nil, nil, nil)
			},
		},
		{
			name:  "failed terminal keeps skipped phases and late contradictory completed outcome",
			state: "failed",
			existing: base("failed", "failed", t0,
				domain.ProgressPhase{Key: "prepare", State: domain.ProgressDone},
				domain.ProgressPhase{Key: "read", State: domain.ProgressSkipped},
				domain.ProgressPhase{Key: "restic", State: domain.ProgressFailed, Bytes: 10, TotalBytes: testUintPtr(100), Percent: testFloatPtr(0.1), SpeedBPS: 50, ETASeconds: &eta},
				domain.ProgressPhase{Key: "publish", State: domain.ProgressSkipped},
			),
			incoming: base("completed", "completed", t0.Add(time.Second),
				domain.ProgressPhase{Key: "prepare", State: domain.ProgressDone},
				domain.ProgressPhase{Key: "read", State: domain.ProgressSkipped},
				domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 20, TotalBytes: testUintPtr(100), Percent: testFloatPtr(0.2)},
				domain.ProgressPhase{Key: "publish", State: domain.ProgressSkipped},
			),
			check: func(t *testing.T, got domain.BackupProgress) {
				if !got.Final || got.Outcome != "failed" {
					t.Fatalf("final/outcome = %v/%q", got.Final, got.Outcome)
				}
				assertProgressPhase(t, got, "prepare", domain.ProgressDone, 0, 0, nil, nil, nil)
				assertProgressPhase(t, got, "read", domain.ProgressSkipped, 0, 0, nil, nil, nil)
				assertProgressPhase(t, got, "restic", domain.ProgressFailed, 20, 0, testUintPtr(100), nil, testFloatPtr(0.2))
				assertProgressPhase(t, got, "publish", domain.ProgressSkipped, 0, 0, nil, nil, nil)
			},
		},
		{
			name:  "cancelled terminal maps late running progress to interrupted",
			state: "cancelled",
			existing: base("cancelled", "cancelled", t0,
				domain.ProgressPhase{Key: "read", State: domain.ProgressDone},
				domain.ProgressPhase{Key: "restic", State: domain.ProgressRunning, Bytes: 5},
			),
			incoming: live(t0.Add(time.Second),
				domain.ProgressPhase{Key: "read", State: domain.ProgressDone},
				domain.ProgressPhase{Key: "restic", State: domain.ProgressRunning, Bytes: 15, SpeedBPS: 20, ETASeconds: &eta},
			),
			check: func(t *testing.T, got domain.BackupProgress) {
				if !got.Final || got.Outcome != "cancelled" {
					t.Fatalf("final/outcome = %v/%q", got.Final, got.Outcome)
				}
				assertProgressPhase(t, got, "read", domain.ProgressDone, 0, 0, nil, nil, nil)
				assertProgressPhase(t, got, "restic", domain.ProgressInterrupted, 15, 0, nil, nil, nil)
			},
		},
		{
			name:  "warnings outcome is completed and summary counters merge monotonically",
			state: "completed_with_warnings",
			existing: func() domain.BackupProgress {
				p := base("completed_with_warnings", "completed", t0,
					domain.ProgressPhase{Key: "restic", State: domain.ProgressDone, Bytes: 30},
				)
				p.NewDataBytes = testUintPtr(20)
				p.NewDataPackedBytes = testUintPtr(5)
				p.FilesNew = testUintPtr(1)
				p.FilesChanged = testUintPtr(2)
				p.FilesUnmodified = testUintPtr(3)
				return p
			}(),
			incoming: func() domain.BackupProgress {
				p := base("failed", "failed", t0.Add(time.Second),
					domain.ProgressPhase{Key: "restic", State: domain.ProgressFailed, Bytes: 10},
				)
				p.NewDataBytes = testUintPtr(10)
				p.NewDataPackedBytes = testUintPtr(8)
				p.FilesNew = testUintPtr(4)
				p.FilesChanged = testUintPtr(1)
				p.FilesUnmodified = testUintPtr(5)
				return p
			}(),
			check: func(t *testing.T, got domain.BackupProgress) {
				if !got.Final || got.Outcome != "completed" {
					t.Fatalf("final/outcome = %v/%q", got.Final, got.Outcome)
				}
				if got.NewDataBytes == nil || *got.NewDataBytes != 20 || got.NewDataPackedBytes == nil || *got.NewDataPackedBytes != 8 ||
					got.FilesNew == nil || *got.FilesNew != 4 || got.FilesChanged == nil || *got.FilesChanged != 2 ||
					got.FilesUnmodified == nil || *got.FilesUnmodified != 5 {
					t.Fatalf("summary counters not merged monotonically: %+v", got)
				}
				assertProgressPhase(t, got, "restic", domain.ProgressDone, 30, 0, nil, nil, nil)
			},
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := progressTestCatalog(t)
			runID := fmt.Sprintf("run-merge-%d", i)
			existingRaw, err := json.Marshal(tc.existing)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = c.DB.Exec(`INSERT INTO schedule_runs(id,schedule_id,state,started_at,finished_at,progress_json) VALUES(?,?,?,?,?,?)`,
				runID, "job-a", tc.state, t0.Format(time.RFC3339Nano), t0.Add(3*time.Second).Format(time.RFC3339Nano), string(existingRaw)); err != nil {
				t.Fatal(err)
			}
			incomingRaw, err := json.Marshal(tc.incoming)
			if err != nil {
				t.Fatal(err)
			}
			if err = newProgressSink(c.DB, runID).write(string(incomingRaw)); err != nil {
				t.Fatal(err)
			}
			tc.check(t, readRunProgress(t, c, runID))
		})
	}
}

func TestProgressSinkNonTerminalLivePreservesFinalAndNormalizesFinalWrite(t *testing.T) {
	c := progressTestCatalog(t)
	t0 := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	existing := domain.BackupProgress{Version: domain.ProgressVersion, Final: true, Outcome: "completed", UpdatedAt: t0, Phases: []domain.ProgressPhase{
		{Key: "restic", State: domain.ProgressDone, Bytes: 50, TotalBytes: testUintPtr(100), Percent: testFloatPtr(0.5)},
	}}
	existingRaw, _ := json.Marshal(existing)
	if _, err := c.DB.Exec(`INSERT INTO schedule_runs(id,schedule_id,state,started_at,progress_json) VALUES('run-live-final','job-a','capturing',?,?)`,
		t0.Format(time.RFC3339Nano), string(existingRaw)); err != nil {
		t.Fatal(err)
	}
	sink := newProgressSink(c.DB, "run-live-final")
	lateLive, _ := json.Marshal(domain.BackupProgress{Version: domain.ProgressVersion, UpdatedAt: t0.Add(time.Second), Phases: []domain.ProgressPhase{
		{Key: "restic", State: domain.ProgressRunning, Bytes: 60, SpeedBPS: 100},
	}})
	if err := sink.write(string(lateLive)); err != nil {
		t.Fatal(err)
	}
	got := readRunProgress(t, c, "run-live-final")
	if !got.Final || got.Outcome != "completed" {
		t.Fatalf("late live on non-terminal row overwrote final snapshot: %+v", got)
	}
	assertProgressPhase(t, got, "restic", domain.ProgressDone, 50, 0, testUintPtr(100), nil, testFloatPtr(0.5))

	finalFailed, _ := json.Marshal(domain.BackupProgress{Version: domain.ProgressVersion, Final: true, Outcome: "failed", UpdatedAt: t0.Add(2 * time.Second), Phases: []domain.ProgressPhase{
		{Key: "restic", State: domain.ProgressFailed, Bytes: 75, TotalBytes: testUintPtr(100), Percent: testFloatPtr(0.25), SpeedBPS: 10},
	}})
	if err := sink.write(string(finalFailed)); err != nil {
		t.Fatal(err)
	}
	got = readRunProgress(t, c, "run-live-final")
	if !got.Final || got.Outcome != "failed" {
		t.Fatalf("non-terminal executor final was not applied: %+v", got)
	}
	assertProgressPhase(t, got, "restic", domain.ProgressFailed, 75, 0, testUintPtr(100), nil, testFloatPtr(0.75))
}

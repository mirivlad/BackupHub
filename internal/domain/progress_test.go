package domain

import (
	"encoding/json"
	"testing"
	"time"
)

func TestProgressJSONRoundTripAndFinalize(t *testing.T) {
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	total := uint64(1000)
	percent := 0.25
	eta := int64(12)
	raw := `{"version":1,"phase":"read","transport":"staging","source_kind":"sftp","updated_at":"2027-01-01T10:00:00Z","phases":[` +
		`{"key":"prepare","state":"done"},{"key":"read","state":"running","bytes":250,"files":2,"total_bytes":1000,"percent":0.25,"speed_bps":20,"eta_seconds":12,"current_path":"dir/file.txt"}]}`
	progress := ParseProgress(raw)
	if progress == nil || progress.Phases[1].Bytes != 250 || progress.Phases[1].TotalBytes == nil ||
		*progress.Phases[1].TotalBytes != total || *progress.Phases[1].Percent != percent || *progress.Phases[1].ETASeconds != eta {
		t.Fatalf("progress round trip failed: %+v", progress)
	}
	finalized := ParseProgress(FinalizeProgressJSON(raw, "interrupted", now.Add(time.Minute)))
	if finalized == nil || !finalized.Final || finalized.Outcome != "interrupted" ||
		finalized.Phases[1].State != ProgressInterrupted || finalized.Phases[1].FinishedAt == nil ||
		finalized.Phases[1].Bytes != 250 {
		t.Fatalf("finalize failed: %+v", finalized)
	}
	if ParseProgress("{broken") != nil || ParseProgress("") != nil || ParseProgress(`{"version":2}`) != nil {
		t.Fatal("invalid progress must be ignored")
	}
}

func TestFinalizeProgressOverridesExecutorFinalOutcomeAndClearsLiveMetrics(t *testing.T) {
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	raw := `{"version":1,"phase":"","final":true,"outcome":"completed","updated_at":"2027-01-01T10:00:00Z","phases":[` +
		`{"key":"prepare","state":"done"},{"key":"read","state":"skipped"},{"key":"restic","state":"done","speed_bps":800,"eta_seconds":8},` +
		`{"key":"verify","state":"done"},{"key":"publish","state":"done"}]}`
	progress := ParseProgress(FinalizeProgressJSON(raw, "interrupted", now.Add(time.Minute)))
	if progress == nil || !progress.Final || progress.Outcome != "interrupted" {
		t.Fatalf("scheduler outcome did not override executor final: %+v", progress)
	}
	if progress.Phases[2].SpeedBPS != 0 || progress.Phases[2].ETASeconds != nil {
		t.Fatalf("finalized phase kept live speed/ETA: %+v", progress.Phases[2])
	}
	if progress.Phases[4].State != ProgressInterrupted {
		t.Fatalf("conflicting last completed phase was not reconciled: %+v", progress.Phases[4])
	}
}

func TestFinalizeProgressTable(t *testing.T) {
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	eta := int64(8)
	phase := func(key string, state ProgressState) ProgressPhase {
		return ProgressPhase{Key: key, State: state, SpeedBPS: 800, ETASeconds: &eta}
	}
	cases := []struct {
		name      string
		progress  BackupProgress
		outcome   string
		wantState []ProgressState
		wantOut   string
	}{
		{
			name: "completed clears live metrics and completes running phase",
			progress: BackupProgress{Version: ProgressVersion, Phases: []ProgressPhase{
				phase("prepare", ProgressDone), phase("read", ProgressSkipped), phase("restic", ProgressRunning), phase("verify", ProgressPending),
			}},
			outcome:   "completed",
			wantState: []ProgressState{ProgressDone, ProgressSkipped, ProgressDone, ProgressPending},
			wantOut:   "completed",
		},
		{
			name: "failed marks current phase failed",
			progress: BackupProgress{Version: ProgressVersion, Phases: []ProgressPhase{
				phase("prepare", ProgressDone), phase("read", ProgressSkipped), phase("restic", ProgressRunning), phase("verify", ProgressPending),
			}},
			outcome:   "failed",
			wantState: []ProgressState{ProgressDone, ProgressSkipped, ProgressFailed, ProgressPending},
			wantOut:   "failed",
		},
		{
			name: "interrupted preserves completed and skipped earlier phases",
			progress: BackupProgress{Version: ProgressVersion, Phases: []ProgressPhase{
				phase("prepare", ProgressDone), phase("read", ProgressDone), phase("restic", ProgressRunning), phase("verify", ProgressPending),
			}},
			outcome:   "interrupted",
			wantState: []ProgressState{ProgressDone, ProgressDone, ProgressInterrupted, ProgressPending},
			wantOut:   "interrupted",
		},
		{
			name: "cancelled maps running phase to interrupted and keeps skipped",
			progress: BackupProgress{Version: ProgressVersion, Phases: []ProgressPhase{
				phase("prepare", ProgressDone), phase("read", ProgressSkipped), phase("restic", ProgressDone), phase("verify", ProgressRunning),
			}},
			outcome:   "cancelled",
			wantState: []ProgressState{ProgressDone, ProgressSkipped, ProgressDone, ProgressInterrupted},
			wantOut:   "cancelled",
		},
		{
			name: "contradictory final completed becomes interrupted on last active phase",
			progress: BackupProgress{Version: ProgressVersion, Final: true, Outcome: "completed", Phases: []ProgressPhase{
				phase("prepare", ProgressDone), phase("read", ProgressSkipped), phase("restic", ProgressDone), phase("publish", ProgressDone),
			}},
			outcome:   "interrupted",
			wantState: []ProgressState{ProgressDone, ProgressSkipped, ProgressDone, ProgressInterrupted},
			wantOut:   "interrupted",
		},
		{
			name: "contradictory final failed becomes interrupted without touching earlier done phase",
			progress: BackupProgress{Version: ProgressVersion, Final: true, Outcome: "failed", Phases: []ProgressPhase{
				phase("prepare", ProgressDone), phase("read", ProgressDone), phase("restic", ProgressFailed), phase("publish", ProgressSkipped),
			}},
			outcome:   "interrupted",
			wantState: []ProgressState{ProgressDone, ProgressDone, ProgressInterrupted, ProgressSkipped},
			wantOut:   "interrupted",
		},
		{
			name: "contradictory final failed becomes completed when scheduler says completed",
			progress: BackupProgress{Version: ProgressVersion, Final: true, Outcome: "failed", Phases: []ProgressPhase{
				phase("prepare", ProgressDone), phase("read", ProgressSkipped), phase("restic", ProgressFailed),
			}},
			outcome:   "completed",
			wantState: []ProgressState{ProgressDone, ProgressSkipped, ProgressDone},
			wantOut:   "completed",
		},
		{
			name: "same previous final keeps failed phase and skipped phases",
			progress: BackupProgress{Version: ProgressVersion, Final: true, Outcome: "failed", Phases: []ProgressPhase{
				phase("prepare", ProgressDone), phase("read", ProgressSkipped), phase("restic", ProgressFailed), phase("publish", ProgressSkipped),
			}},
			outcome:   "failed",
			wantState: []ProgressState{ProgressDone, ProgressSkipped, ProgressFailed, ProgressSkipped},
			wantOut:   "failed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.progress)
			if err != nil {
				t.Fatal(err)
			}
			got := ParseProgress(FinalizeProgressJSON(string(raw), tc.outcome, now.Add(time.Minute)))
			if got == nil || !got.Final || got.Outcome != tc.wantOut {
				t.Fatalf("final/outcome = %+v, want %q", got, tc.wantOut)
			}
			if len(got.Phases) != len(tc.wantState) {
				t.Fatalf("phases = %+v", got.Phases)
			}
			for i, want := range tc.wantState {
				phase := got.Phases[i]
				if phase.State != want {
					t.Fatalf("phase %d state = %s, want %s (%+v)", i, phase.State, want, got.Phases)
				}
				if phase.SpeedBPS != 0 || phase.ETASeconds != nil {
					t.Fatalf("phase %d kept live metrics: %+v", i, phase)
				}
			}
		})
	}
}

func TestProgressTotalsNormalizationTable(t *testing.T) {
	totalBytes := uint64(100)
	totalFiles := uint64(10)
	zero := uint64(0)
	stale := 0.5
	cases := []struct {
		name        string
		phase       ProgressPhase
		wantBytes   *uint64
		wantFiles   *uint64
		wantPercent *float64
	}{
		{name: "derives percent from bytes and total", phase: ProgressPhase{Bytes: 100, TotalBytes: &totalBytes, Percent: &stale}, wantBytes: &totalBytes, wantPercent: floatPtr(1)},
		{name: "derives partial percent from bytes and total", phase: ProgressPhase{Bytes: 25, TotalBytes: &totalBytes}, wantBytes: &totalBytes, wantPercent: floatPtr(0.25)},
		{name: "clamps percent when counters exceed total", phase: ProgressPhase{Bytes: 150, TotalBytes: &totalBytes}, wantBytes: &totalBytes, wantPercent: floatPtr(1)},
		{name: "clears zero total and stale percent", phase: ProgressPhase{Bytes: 10, TotalBytes: &zero, Percent: &stale}, wantPercent: nil},
		{name: "clears percent when total unknown", phase: ProgressPhase{Bytes: 10, Percent: &stale}},
		{name: "falls back to file total when byte total unknown", phase: ProgressPhase{Files: 5, TotalFiles: &totalFiles, Percent: &stale}, wantFiles: &totalFiles, wantPercent: floatPtr(0.5)},
		{name: "prefers byte total over file total for percent", phase: ProgressPhase{Bytes: 25, TotalBytes: &totalBytes, Files: 9, TotalFiles: &totalFiles}, wantBytes: &totalBytes, wantFiles: &totalFiles, wantPercent: floatPtr(0.25)},
		{name: "clears zero file total", phase: ProgressPhase{Files: 5, TotalFiles: &zero, Percent: &stale}, wantPercent: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			progress := tc.phase
			NormalizeProgressTotals(&progress)
			if !uintPtrValueEqual(progress.TotalBytes, tc.wantBytes) || !uintPtrValueEqual(progress.TotalFiles, tc.wantFiles) ||
				!floatPtrValueEqual(progress.Percent, tc.wantPercent) {
				t.Fatalf("normalized phase = %+v, want total_bytes=%v total_files=%v percent=%v",
					progress, uintPtrValue(tc.wantBytes), uintPtrValue(tc.wantFiles), floatPtrValue(tc.wantPercent))
			}
		})
	}
}

func floatPtr(v float64) *float64 { return &v }

func uintPtrValue(p *uint64) any {
	if p == nil {
		return nil
	}
	return *p
}

func uintPtrValueEqual(a, b *uint64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func floatPtrValue(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func floatPtrValueEqual(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

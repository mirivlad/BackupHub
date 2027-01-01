package domain

import (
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

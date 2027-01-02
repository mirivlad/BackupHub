package domain

import (
	"encoding/json"
	"testing"
	"time"
)

func TestIndependent73FinalizeInterruptedPreservesCompletedEarlierPhases(t *testing.T) {
	p := BackupProgress{Version: ProgressVersion, Phases: []ProgressPhase{{Key: "prepare", State: ProgressDone}, {Key: "read", State: ProgressDone}, {Key: "restic", State: ProgressRunning}}}
	raw, _ := json.Marshal(p)
	got := ParseProgress(FinalizeProgressJSON(string(raw), "interrupted", time.Now()))
	if got.Phases[0].State != ProgressDone || got.Phases[1].State != ProgressDone || got.Phases[2].State != ProgressInterrupted {
		t.Fatalf("previous completed phase changed when only restic was interrupted: %+v", got.Phases)
	}
}

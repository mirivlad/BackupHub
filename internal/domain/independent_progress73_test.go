package domain

import (
	"encoding/json"
	"testing"
	"time"
)

func TestIndependent73RecoveryReconcilesExecutorFinalBeforeSchedulerCommit(t *testing.T) {
	p := BackupProgress{Version: ProgressVersion, Final: true, Outcome: "completed", Phases: []ProgressPhase{{Key: "publish", State: ProgressDone}}}
	raw, _ := json.Marshal(p)
	r := ParseProgress(FinalizeProgressJSON(string(raw), "interrupted", time.Now()))
	if r.Outcome != "interrupted" {
		t.Fatalf("scheduler recovered interrupted run, but progress says %q", r.Outcome)
	}
}

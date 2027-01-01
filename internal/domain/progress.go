package domain

import (
	"encoding/json"
	"time"
)

// BackupProgress is the durable, non-secret snapshot of one backup attempt.
// It is stored on the attempt row and throttled by the executor; it is not a
// separate telemetry store. Counters describe the current attempt only.
type BackupProgress struct {
	Version            int             `json:"version"`
	Phase              string          `json:"phase,omitempty"`
	Phases             []ProgressPhase `json:"phases"`
	SourceKind         string          `json:"source_kind,omitempty"`
	Transport          string          `json:"transport,omitempty"`
	UpdatedAt          time.Time       `json:"updated_at"`
	Final              bool            `json:"final,omitempty"`
	Outcome            string          `json:"outcome,omitempty"`
	NewDataBytes       *uint64         `json:"new_data_bytes,omitempty"`
	NewDataPackedBytes *uint64         `json:"new_data_packed_bytes,omitempty"`
	FilesNew           *uint64         `json:"files_new,omitempty"`
	FilesChanged       *uint64         `json:"files_changed,omitempty"`
	FilesUnmodified    *uint64         `json:"files_unmodified,omitempty"`
}

type ProgressState string

const (
	ProgressPending     ProgressState = "pending"
	ProgressRunning     ProgressState = "running"
	ProgressDone        ProgressState = "done"
	ProgressFailed      ProgressState = "failed"
	ProgressSkipped     ProgressState = "skipped"
	ProgressInterrupted ProgressState = "interrupted"
)

// ProgressPhase records timestamps and counters separately for one stage.
// TotalBytes/TotalFiles and Percent are only set when an existing stream
// reported a reliable total; speed and ETA are also only populated when they
// can be estimated from observed progress.
type ProgressPhase struct {
	Key            string        `json:"key"`
	State          ProgressState `json:"state"`
	Detail         string        `json:"detail,omitempty"`
	StartedAt      *time.Time    `json:"started_at,omitempty"`
	FinishedAt     *time.Time    `json:"finished_at,omitempty"`
	LastProgressAt *time.Time    `json:"last_progress_at,omitempty"`
	Bytes          uint64        `json:"bytes,omitempty"`
	Files          uint64        `json:"files,omitempty"`
	TotalBytes     *uint64       `json:"total_bytes,omitempty"`
	TotalFiles     *uint64       `json:"total_files,omitempty"`
	Percent        *float64      `json:"percent,omitempty"`
	SpeedBPS       float64       `json:"speed_bps,omitempty"`
	ETASeconds     *int64        `json:"eta_seconds,omitempty"`
	CurrentPath    string        `json:"current_path,omitempty"`
}

const ProgressVersion = 1

// ParseProgress tolerates empty or legacy values and never fails a read.
// Derived totals/percent are normalized on read so API and UI consumers never
// observe stale estimates or percentages disagreeing with actual counters.
func ParseProgress(raw string) *BackupProgress {
	if raw == "" {
		return nil
	}
	var progress BackupProgress
	if err := json.Unmarshal([]byte(raw), &progress); err != nil || progress.Version != ProgressVersion {
		return nil
	}
	for i := range progress.Phases {
		NormalizeProgressTotals(&progress.Phases[i])
	}
	return &progress
}

// ProgressOutcomeForState maps the scheduler's durable run state to the
// authoritative terminal progress outcome.
func ProgressOutcomeForState(state JobState) string {
	switch state {
	case JobCompleted, JobWarnings:
		return "completed"
	case JobInterrupted:
		return "interrupted"
	case JobCancelled:
		return "cancelled"
	default:
		return "failed"
	}
}

func terminalPhaseState(outcome string) ProgressState {
	switch outcome {
	case "completed":
		return ProgressDone
	case "interrupted", "cancelled":
		return ProgressInterrupted
	default:
		return ProgressFailed
	}
}

// NormalizeProgressTotals keeps phase totals, counters and percent consistent:
// invalid/zero totals are treated as unknown, percent is derived only from a
// known positive total, and percent is cleared when the total is unknown.
func NormalizeProgressTotals(phase *ProgressPhase) {
	if phase.TotalBytes != nil && *phase.TotalBytes == 0 {
		phase.TotalBytes = nil
	}
	if phase.TotalFiles != nil && *phase.TotalFiles == 0 {
		phase.TotalFiles = nil
	}
	if phase.TotalBytes != nil && *phase.TotalBytes > 0 {
		ratio := min(1, max(0, float64(phase.Bytes)/float64(*phase.TotalBytes)))
		phase.Percent = &ratio
	} else if phase.TotalFiles != nil && *phase.TotalFiles > 0 {
		ratio := min(1, max(0, float64(phase.Files)/float64(*phase.TotalFiles)))
		phase.Percent = &ratio
	} else {
		phase.Percent = nil
	}
}

// FinalizeProgressJSON applies the scheduler's authoritative terminal outcome,
// clears live speed/ETA, and marks currently running phases with the matching
// terminal state. Earlier completed/skipped phases stay intact; only a
// contradictory previous final record with no running phase has its last
// completed/failed phase reconciled to the durable state.
func FinalizeProgressJSON(raw, outcome string, at time.Time) string {
	progress := ParseProgress(raw)
	if progress == nil {
		return raw
	}
	finished := at.UTC()
	previousFinal := progress.Final
	previousOutcome := progress.Outcome
	progress.Final = true
	progress.Outcome = outcome
	if progress.UpdatedAt.IsZero() {
		progress.UpdatedAt = finished
	} else {
		progress.UpdatedAt = progress.UpdatedAt.UTC()
	}
	lastActive := -1
	hadRunning := false
	for i := range progress.Phases {
		phase := &progress.Phases[i]
		phase.SpeedBPS = 0
		phase.ETASeconds = nil
		switch phase.State {
		case ProgressRunning:
			hadRunning = true
			phase.State = terminalPhaseState(outcome)
			if phase.FinishedAt == nil {
				phase.FinishedAt = &finished
			}
		case ProgressDone, ProgressFailed:
			lastActive = i
		}
		NormalizeProgressTotals(phase)
	}
	// Preserve completed/skipped earlier phases when a current running phase
	// carries the terminal state. Only reconcile a contradictory previous
	// final record (already marked final with a different outcome) when no
	// running phase exists; the last completed/failed phase then takes the
	// durable terminal state.
	if previousFinal && previousOutcome != "" && previousOutcome != outcome && !hadRunning && lastActive >= 0 {
		target := terminalPhaseState(outcome)
		if progress.Phases[lastActive].State != target {
			progress.Phases[lastActive].State = target
			if progress.Phases[lastActive].FinishedAt == nil {
				progress.Phases[lastActive].FinishedAt = &finished
			}
		}
	}
	encoded, err := json.Marshal(progress)
	if err != nil {
		return raw
	}
	return string(encoded)
}

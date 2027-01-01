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
func ParseProgress(raw string) *BackupProgress {
	if raw == "" {
		return nil
	}
	var progress BackupProgress
	if err := json.Unmarshal([]byte(raw), &progress); err != nil || progress.Version != ProgressVersion {
		return nil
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

// FinalizeProgressJSON applies the scheduler's authoritative terminal outcome,
// clears live speed/ETA, and marks still-running phases with the matching
// terminal state. Existing counters and paths are preserved.
func FinalizeProgressJSON(raw, outcome string, at time.Time) string {
	progress := ParseProgress(raw)
	if progress == nil {
		return raw
	}
	finished := at.UTC()
	previousOutcome := progress.Outcome
	progress.Final = true
	progress.Outcome = outcome
	progress.UpdatedAt = finished
	lastActive := -1
	for i := range progress.Phases {
		phase := &progress.Phases[i]
		phase.SpeedBPS = 0
		phase.ETASeconds = nil
		switch phase.State {
		case ProgressRunning:
			phase.State = terminalPhaseState(outcome)
			if phase.FinishedAt == nil {
				phase.FinishedAt = &finished
			}
		case ProgressDone, ProgressFailed:
			lastActive = i
		}
	}
	// If the executor recorded a different final outcome (or recovery marked
	// the scheduler attempt terminal after executor progress), make the last
	// active phase match the authoritative scheduler outcome.
	if outcome != previousOutcome && outcome != "completed" && lastActive >= 0 {
		progress.Phases[lastActive].State = terminalPhaseState(outcome)
		if progress.Phases[lastActive].FinishedAt == nil {
			progress.Phases[lastActive].FinishedAt = &finished
		}
	}
	encoded, err := json.Marshal(progress)
	if err != nil {
		return raw
	}
	return string(encoded)
}

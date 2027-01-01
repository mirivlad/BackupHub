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

// FinalizeProgressJSON marks any still-running phase as interrupted and saves
// the final outcome after a service restart or hard interruption.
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
	lastDone := -1
	for i := range progress.Phases {
		phase := &progress.Phases[i]
		phase.SpeedBPS = 0
		phase.ETASeconds = nil
		switch phase.State {
		case ProgressRunning:
			if outcome == "completed" {
				phase.State = ProgressDone
			} else {
				phase.State = ProgressInterrupted
			}
			if phase.FinishedAt == nil {
				phase.FinishedAt = &finished
			}
		case ProgressDone:
			lastDone = i
		}
	}
	// If the executor had already published a final completed record, but the
	// scheduler's durable commit never happened and recovery marked the attempt
	// interrupted, the scheduler is authoritative. Mark the last completed
	// phase as interrupted so the progress timeline does not contradict it.
	if outcome != "completed" && previousOutcome == "completed" && lastDone >= 0 {
		progress.Phases[lastDone].State = ProgressInterrupted
		if progress.Phases[lastDone].FinishedAt == nil {
			progress.Phases[lastDone].FinishedAt = &finished
		}
	}
	encoded, err := json.Marshal(progress)
	if err != nil {
		return raw
	}
	return string(encoded)
}

package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/mirivlad/BackupHub/internal/domain"
)

const (
	progressSinkWriteTimeout = time.Second
	progressSinkRetryWindow  = 30 * time.Second
	progressFinalWait        = time.Second
)

// progressSink is a bounded, per-attempt persistence worker. The capture /
// Restic hot path only hands over the latest snapshot without waiting for
// SQLite; intermediate snapshots are coalesced to one latest pending value,
// and a failed write is retained/retried instead of losing the dirty snapshot.
// A final snapshot is written even if the scheduler has already set
// finished_at on the run row.
type progressSink struct {
	db    *sql.DB
	runID string

	mu          sync.Mutex
	cond        *sync.Cond
	started     bool
	pending     string
	pendingSet  bool
	finalQueued bool
	finalDone   chan struct{}
}

func newProgressSink(db *sql.DB, runID string) *progressSink {
	sink := &progressSink{db: db, runID: runID}
	sink.cond = sync.NewCond(&sink.mu)
	return sink
}

func (p *progressSink) submit(progress domain.BackupProgress) {
	if p == nil {
		return
	}
	raw, err := json.Marshal(progress)
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.started {
		p.started = true
		p.finalDone = make(chan struct{})
		go p.run()
	}
	p.pending = string(raw)
	p.pendingSet = true
	if progress.Final {
		p.finalQueued = true
	}
	p.cond.Signal()
}

func (p *progressSink) waitFinal(timeout time.Duration) {
	if p == nil {
		return
	}
	p.mu.Lock()
	started, queued, done := p.started, p.finalQueued, p.finalDone
	p.mu.Unlock()
	if !started || !queued || done == nil {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func (p *progressSink) run() {
	defer close(p.finalDone)
	retryDelay := 100 * time.Millisecond
	var retryDeadline time.Time
	for {
		p.mu.Lock()
		for !p.pendingSet {
			p.cond.Wait()
		}
		raw := p.pending
		p.pending = ""
		p.pendingSet = false
		isFinal := p.finalQueued
		p.mu.Unlock()

		err := p.write(raw)
		if err == nil {
			retryDelay = 100 * time.Millisecond
			retryDeadline = time.Time{}
			p.mu.Lock()
			if isFinal && !p.pendingSet {
				p.mu.Unlock()
				return
			}
			p.mu.Unlock()
			continue
		}
		if permanentProgressDBError(err) {
			p.mu.Lock()
			p.started = false
			p.mu.Unlock()
			return
		}
		p.mu.Lock()
		if !p.pendingSet {
			p.pending = raw
			p.pendingSet = true
		}
		if isFinal {
			if retryDeadline.IsZero() {
				retryDeadline = time.Now().Add(progressSinkRetryWindow)
			} else if time.Now().After(retryDeadline) {
				p.mu.Unlock()
				return
			}
		}
		p.mu.Unlock()
		time.Sleep(retryDelay)
		if retryDelay < time.Second {
			retryDelay *= 2
			if retryDelay > time.Second {
				retryDelay = time.Second
			}
		}
	}
}

func (p *progressSink) write(raw string) error {
	ctx, cancel := context.WithTimeout(context.Background(), progressSinkWriteTimeout)
	defer cancel()
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var state string
	var finished sql.NullString
	var existingRaw string
	err = tx.QueryRowContext(ctx, `SELECT state,finished_at,COALESCE(progress_json,'') FROM schedule_runs WHERE id=?`, p.runID).
		Scan(&state, &finished, &existingRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	durableState := domain.JobState(state)
	terminal := finished.Valid || terminalAttemptState(durableState)
	incoming := domain.ParseProgress(raw)
	candidate := raw
	if terminal {
		outcome := domain.ProgressOutcomeForState(durableState)
		existing := domain.ParseProgress(existingRaw)
		baseRaw := ""
		finalizeAt := time.Now().UTC()
		switch {
		case existing != nil:
			merged := *existing
			if !existing.UpdatedAt.IsZero() {
				finalizeAt = existing.UpdatedAt
			}
			if incoming != nil {
				merged = mergeProgressCounters(merged, *incoming)
				if incoming.UpdatedAt.After(finalizeAt) {
					finalizeAt = incoming.UpdatedAt
				}
			}
			encoded, marshalErr := json.Marshal(merged)
			if marshalErr != nil {
				return marshalErr
			}
			baseRaw = string(encoded)
		case incoming != nil:
			baseRaw = raw
			if !incoming.UpdatedAt.IsZero() {
				finalizeAt = incoming.UpdatedAt
			}
		}
		if baseRaw == "" {
			return nil
		}
		candidate = domain.FinalizeProgressJSON(baseRaw, outcome, finalizeAt)
	} else {
		existing := domain.ParseProgress(existingRaw)
		if incoming == nil {
			return nil
		}
		switch {
		case existing != nil && existing.Final && !incoming.Final:
			candidate = existingRaw
		case incoming.Final:
			at := incoming.UpdatedAt
			if at.IsZero() {
				at = time.Now().UTC()
			}
			candidate = domain.FinalizeProgressJSON(raw, incoming.Outcome, at)
		default:
			candidate = raw
		}
	}
	if candidate == "" || candidate == existingRaw {
		return nil
	}
	if _, err = tx.ExecContext(ctx, `UPDATE schedule_runs SET progress_json=? WHERE id=?`, candidate, p.runID); err != nil {
		return err
	}
	return tx.Commit()
}

func terminalAttemptState(state domain.JobState) bool {
	switch state {
	case domain.JobCompleted, domain.JobWarnings, domain.JobFailed, domain.JobInterrupted, domain.JobCancelled, domain.JobStale, domain.JobWaiting:
		return true
	default:
		return false
	}
}

// mergeProgressCounters supplements the durable/base snapshot with counters
// and newer path/progress data from a late snapshot. Base terminal states and
// outcome stay authoritative; pending base phases may adopt a started state
// and FinalizeProgressJSON maps it to the durable terminal outcome.
func mergeProgressCounters(base, other domain.BackupProgress) domain.BackupProgress {
	if base.SourceKind == "" {
		base.SourceKind = other.SourceKind
	}
	if base.Transport == "" {
		base.Transport = other.Transport
	}
	copyUint := func(dst **uint64, src *uint64) {
		if *dst == nil && src != nil {
			v := *src
			*dst = &v
		}
	}
	copyUint(&base.NewDataBytes, other.NewDataBytes)
	copyUint(&base.NewDataPackedBytes, other.NewDataPackedBytes)
	copyUint(&base.FilesNew, other.FilesNew)
	copyUint(&base.FilesChanged, other.FilesChanged)
	copyUint(&base.FilesUnmodified, other.FilesUnmodified)
	for i := range base.Phases {
		for j := range other.Phases {
			if base.Phases[i].Key != other.Phases[j].Key {
				continue
			}
			if other.Phases[j].Bytes > base.Phases[i].Bytes {
				base.Phases[i].Bytes = other.Phases[j].Bytes
			}
			if other.Phases[j].Files > base.Phases[i].Files {
				base.Phases[i].Files = other.Phases[j].Files
			}
			if base.Phases[i].State == domain.ProgressPending && other.Phases[j].State != domain.ProgressPending {
				base.Phases[i].State = other.Phases[j].State
			}
			if base.Phases[i].StartedAt == nil && other.Phases[j].StartedAt != nil {
				v := *other.Phases[j].StartedAt
				base.Phases[i].StartedAt = &v
			}
			if base.Phases[i].FinishedAt == nil && other.Phases[j].FinishedAt != nil {
				v := *other.Phases[j].FinishedAt
				base.Phases[i].FinishedAt = &v
			}
			if base.Phases[i].TotalBytes == nil && other.Phases[j].TotalBytes != nil {
				v := *other.Phases[j].TotalBytes
				base.Phases[i].TotalBytes = &v
			}
			if base.Phases[i].TotalFiles == nil && other.Phases[j].TotalFiles != nil {
				v := *other.Phases[j].TotalFiles
				base.Phases[i].TotalFiles = &v
			}
			otherTime := other.Phases[j].LastProgressAt
			baseTime := base.Phases[i].LastProgressAt
			if otherTime != nil && (baseTime == nil || otherTime.After(*baseTime)) {
				base.Phases[i].LastProgressAt = otherTime
				if other.Phases[j].CurrentPath != "" {
					base.Phases[i].CurrentPath = other.Phases[j].CurrentPath
				}
			}
			if base.Phases[i].CurrentPath == "" {
				base.Phases[i].CurrentPath = other.Phases[j].CurrentPath
			}
			break
		}
	}
	return base
}

func permanentProgressDBError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, sql.ErrConnDone) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "database is closed") || strings.Contains(message, "sql: database is closed")
}

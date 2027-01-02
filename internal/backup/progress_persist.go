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
// and FinalizeProgressJSON maps it to the durable terminal outcome. Counters
// are monotonic, while totals/percent follow the newest trustworthy snapshot:
// a newer snapshot with unknown/invalid totals clears stale estimates and the
// percentage is always derived from the merged counters and valid totals.
func mergeProgressCounters(base, other domain.BackupProgress) domain.BackupProgress {
	if base.SourceKind == "" {
		base.SourceKind = other.SourceKind
	}
	if base.Transport == "" {
		base.Transport = other.Transport
	}
	if base.Phase == "" {
		base.Phase = other.Phase
	}
	base.NewDataBytes = maxProgressUint(base.NewDataBytes, other.NewDataBytes)
	base.NewDataPackedBytes = maxProgressUint(base.NewDataPackedBytes, other.NewDataPackedBytes)
	base.FilesNew = maxProgressUint(base.FilesNew, other.FilesNew)
	base.FilesChanged = maxProgressUint(base.FilesChanged, other.FilesChanged)
	base.FilesUnmodified = maxProgressUint(base.FilesUnmodified, other.FilesUnmodified)
	for i := range base.Phases {
		basePhase := &base.Phases[i]
		var otherPhase *domain.ProgressPhase
		for j := range other.Phases {
			if basePhase.Key == other.Phases[j].Key {
				otherPhase = &other.Phases[j]
				break
			}
		}
		if otherPhase != nil {
			otherNewer := progressPhaseTime(other, *otherPhase).After(progressPhaseTime(base, *basePhase))
			if otherPhase.Bytes > basePhase.Bytes {
				basePhase.Bytes = otherPhase.Bytes
			}
			if otherPhase.Files > basePhase.Files {
				basePhase.Files = otherPhase.Files
			}
			if basePhase.State == domain.ProgressPending && otherPhase.State != domain.ProgressPending {
				basePhase.State = otherPhase.State
			}
			if basePhase.StartedAt == nil && otherPhase.StartedAt != nil {
				v := *otherPhase.StartedAt
				basePhase.StartedAt = &v
			}
			if basePhase.FinishedAt == nil && otherPhase.FinishedAt != nil {
				v := *otherPhase.FinishedAt
				basePhase.FinishedAt = &v
			}
			basePhase.TotalBytes = mergeProgressTotal(basePhase.TotalBytes, otherPhase.TotalBytes, otherNewer)
			basePhase.TotalFiles = mergeProgressTotal(basePhase.TotalFiles, otherPhase.TotalFiles, otherNewer)
			otherTime := otherPhase.LastProgressAt
			baseTime := basePhase.LastProgressAt
			if otherTime != nil && (baseTime == nil || otherTime.After(*baseTime)) {
				v := *otherTime
				basePhase.LastProgressAt = &v
				if otherPhase.CurrentPath != "" {
					basePhase.CurrentPath = otherPhase.CurrentPath
				}
			}
			if basePhase.CurrentPath == "" {
				basePhase.CurrentPath = otherPhase.CurrentPath
			}
		}
		domain.NormalizeProgressTotals(basePhase)
	}
	if other.UpdatedAt.After(base.UpdatedAt) {
		base.UpdatedAt = other.UpdatedAt
	}
	return base
}

func maxProgressUint(base, other *uint64) *uint64 {
	if base == nil && other == nil {
		return nil
	}
	value := uint64(0)
	if base != nil {
		value = *base
	}
	if other != nil && *other > value {
		value = *other
	}
	return &value
}

func mergeProgressTotal(base, other *uint64, otherNewer bool) *uint64 {
	baseValid := base != nil && *base > 0
	otherValid := other != nil && *other > 0
	if otherNewer {
		if !otherValid {
			return nil
		}
		value := *other
		return &value
	}
	if baseValid {
		value := *base
		return &value
	}
	if otherValid {
		value := *other
		return &value
	}
	return nil
}

func progressPhaseTime(progress domain.BackupProgress, phase domain.ProgressPhase) time.Time {
	latest := progress.UpdatedAt
	for _, candidate := range []*time.Time{phase.StartedAt, phase.FinishedAt, phase.LastProgressAt} {
		if candidate != nil && candidate.After(latest) {
			latest = *candidate
		}
	}
	return latest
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

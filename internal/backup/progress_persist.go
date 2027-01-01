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
	_, err := p.db.ExecContext(ctx, `UPDATE schedule_runs SET progress_json=? WHERE id=?`, raw, p.runID)
	return err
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

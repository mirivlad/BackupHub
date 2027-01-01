package backup

import (
	"context"
	"sync"
	"time"

	"github.com/mirivlad/BackupHub/internal/domain"
	"github.com/mirivlad/BackupHub/internal/scheduler"
)

type attemptProgressKey struct{}
type attemptProgress struct {
	mu sync.Mutex

	CaptureFiles, CaptureBytes uint64
	ResticFiles, ResticBytes   uint64
	CapturePath, ResticPath    string
	Dialect                    string
	CaptureAt, ResticAt        time.Time

	progress           domain.BackupProgress
	phaseIndex         map[string]int
	rates              map[string]*rateWindow
	totalSince         map[string]time.Time
	wantTotalFiles     map[string]uint64
	wantTotalBytes     map[string]uint64
	resticExplicit     bool
	resticScanFinished bool
	lastProgress       map[string]*time.Time
	nameEncoding       string
	persist            func(domain.BackupProgress)
	now                func() time.Time
	persistEach        time.Duration
	lastPersist        time.Time
	dirty              bool
	finished           bool
}

type resticSummaryData struct {
	DataAdded           *uint64
	DataAddedPacked     *uint64
	TotalFilesProcessed *uint64
	TotalBytesProcessed *uint64
	FilesNew            *uint64
	FilesChanged        *uint64
	FilesUnmodified     *uint64
}

func newProgressTracker(persist func(domain.BackupProgress)) *attemptProgress {
	return newProgressTrackerAt(persist, time.Now)
}

func newProgressTrackerAt(persist func(domain.BackupProgress), clock func() time.Time) *attemptProgress {
	a := &attemptProgress{persist: persist, now: clock}
	a.mu.Lock()
	now := a.now()
	a.initLocked(now)
	phase := a.phaseLocked("prepare")
	phase.State = domain.ProgressRunning
	started := now.UTC()
	phase.StartedAt = &started
	a.progress.Phase = "prepare"
	a.mu.Unlock()
	return a
}

func attemptStats(ctx context.Context) *attemptProgress {
	p, _ := ctx.Value(attemptProgressKey{}).(*attemptProgress)
	return p
}

func (a *attemptProgress) initLocked(now time.Time) {
	if a.now == nil {
		a.now = time.Now
		now = a.now()
	}
	if a.persistEach <= 0 {
		a.persistEach = progressPersistInterval
	}
	if a.progress.Version != domain.ProgressVersion || len(a.progress.Phases) != len(progressPhaseKeys) {
		a.progress = newProgress(now)
	}
	if a.phaseIndex == nil {
		a.phaseIndex = make(map[string]int, len(progressPhaseKeys))
		for i, key := range progressPhaseKeys {
			a.phaseIndex[key] = i
		}
	}
	if a.rates == nil {
		a.rates = map[string]*rateWindow{}
	}
	if a.totalSince == nil {
		a.totalSince = map[string]time.Time{}
	}
	if a.lastProgress == nil {
		a.lastProgress = map[string]*time.Time{}
	}
	if a.wantTotalFiles == nil {
		a.wantTotalFiles = map[string]uint64{}
	}
	if a.wantTotalBytes == nil {
		a.wantTotalBytes = map[string]uint64{}
	}
}

func (a *attemptProgress) markProgressLocked(phase *domain.ProgressPhase, key string, now time.Time) {
	ptr := a.lastProgress[key]
	if ptr == nil {
		value := now.UTC()
		ptr = &value
		a.lastProgress[key] = ptr
	} else {
		*ptr = now.UTC()
	}
	phase.LastProgressAt = ptr
}

func (a *attemptProgress) nowLocked() time.Time {
	if a.now == nil {
		a.now = time.Now
	}
	return a.now()
}

func (a *attemptProgress) phaseLocked(key string) *domain.ProgressPhase {
	return &a.progress.Phases[a.phaseIndex[key]]
}

func (a *attemptProgress) recordRateLocked(key string, now time.Time, value uint64) {
	rate := a.rates[key]
	if rate == nil {
		rate = &rateWindow{}
		a.rates[key] = rate
	}
	rate.observe(now, value)
}

func (a *attemptProgress) maybePersistLocked(now time.Time, force bool) {
	if a.finished {
		return
	}
	if a.refreshMetricsLocked(now) {
		a.dirty = true
	}
	if !a.dirty {
		return
	}
	if !force && !a.lastPersist.IsZero() && now.Sub(a.lastPersist) < a.persistEach {
		return
	}
	a.progress.UpdatedAt = now.UTC()
	if a.persist != nil {
		a.persist(cloneProgress(a.progress))
	}
	a.lastPersist = now
	a.dirty = false
}

// startHeartbeat periodically refreshes freshness/speed/ETA and flushes the
// last dirty snapshot after a throttle window even when the source is silent.
func (a *attemptProgress) startHeartbeat(interval time.Duration) func() {
	if interval <= 0 {
		interval = progressHeartbeatEvery
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				a.mu.Lock()
				if !a.finished {
					now := a.nowLocked()
					a.initLocked(now)
					a.maybePersistLocked(now, false)
				}
				a.mu.Unlock()
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

func (a *attemptProgress) completePrepareLocked(now time.Time) {
	phase := a.phaseLocked("prepare")
	if phase.State == domain.ProgressPending || phase.State == domain.ProgressRunning {
		if phase.StartedAt == nil {
			started := now.UTC()
			phase.StartedAt = &started
		}
		phase.State = domain.ProgressDone
		finished := now.UTC()
		phase.FinishedAt = &finished
		a.dirty = true
	}
}

func (a *attemptProgress) ensureReadLocked(now time.Time) *domain.ProgressPhase {
	a.completePrepareLocked(now)
	phase := a.phaseLocked("read")
	if phase.State == domain.ProgressPending {
		phase.State = domain.ProgressRunning
		started := now.UTC()
		phase.StartedAt = &started
		a.progress.Phase = "read"
		a.dirty = true
	}
	return phase
}

// noteProgressPrepare updates the connection/preparation stage detail.
func noteProgressPrepare(ctx context.Context, detail string) {
	if a := attemptStats(ctx); a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		now := a.nowLocked()
		a.initLocked(now)
		phase := a.phaseLocked("prepare")
		if phase.State == domain.ProgressPending {
			phase.State = domain.ProgressRunning
			started := now.UTC()
			phase.StartedAt = &started
		}
		phase.Detail = sanitizeProgressDetail(detail)
		a.progress.Phase = "prepare"
		a.dirty = true
		a.maybePersistLocked(now, false)
	}
}

func noteProgressNameEncoding(ctx context.Context, encoding string) {
	if a := attemptStats(ctx); a != nil {
		a.mu.Lock()
		a.nameEncoding = encoding
		a.mu.Unlock()
	}
}

func noteProgressSource(ctx context.Context, kind, transport string) {
	if a := attemptStats(ctx); a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		now := a.nowLocked()
		a.initLocked(now)
		a.progress.SourceKind = kind
		a.progress.Transport = transport
		a.dirty = true
		a.maybePersistLocked(now, true)
	}
}

// noteReadStart records that the source connection is established and data
// transfer is starting. It is also a safe fallback for older callers.
func noteReadStart(ctx context.Context, detail string) {
	if a := attemptStats(ctx); a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		now := a.nowLocked()
		a.initLocked(now)
		a.completePrepareLocked(now)
		phase := a.phaseLocked("read")
		if phase.State == domain.ProgressPending || phase.State == domain.ProgressSkipped {
			phase.State = domain.ProgressRunning
			started := now.UTC()
			phase.StartedAt = &started
			a.recordRateLocked("read", now, phase.Bytes)
		}
		if detail != "" {
			phase.Detail = sanitizeProgressDetail(detail)
		}
		a.progress.Phase = "read"
		a.dirty = true
		a.maybePersistLocked(now, true)
	}
}

// noteReadSkipped marks the separate capture stage as not applicable for
// local or direct-mount sources, where Restic performs the read itself.
func noteReadSkipped(ctx context.Context, transport string) {
	if a := attemptStats(ctx); a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		now := a.nowLocked()
		a.initLocked(now)
		a.completePrepareLocked(now)
		phase := a.phaseLocked("read")
		phase.State = domain.ProgressSkipped
		detail := "Прямое чтение выполняет Restic"
		if transport == "local" {
			detail = "Локальный каталог читает Restic"
		}
		phase.Detail = detail
		finished := now.UTC()
		phase.FinishedAt = &finished
		a.dirty = true
		a.maybePersistLocked(now, true)
	}
}

func (a *attemptProgress) startPhaseLocked(now time.Time, key, detail string) *domain.ProgressPhase {
	phase := a.phaseLocked(key)
	if phase.State == domain.ProgressPending {
		phase.State = domain.ProgressRunning
		started := now.UTC()
		phase.StartedAt = &started
		a.recordRateLocked(key, now, phase.Bytes)
	}
	if phase.State == domain.ProgressRunning && detail != "" {
		phase.Detail = sanitizeProgressDetail(detail)
	}
	a.progress.Phase = key
	a.dirty = true
	return phase
}

func (a *attemptProgress) completePhaseLocked(now time.Time, key, detail string) {
	phase := a.phaseLocked(key)
	if phase.State == domain.ProgressPending {
		started := now.UTC()
		phase.StartedAt = &started
		phase.State = domain.ProgressRunning
	}
	if phase.State == domain.ProgressRunning {
		phase.State = domain.ProgressDone
		finished := now.UTC()
		phase.FinishedAt = &finished
		if detail != "" {
			phase.Detail = sanitizeProgressDetail(detail)
		}
		if a.progress.Phase == key {
			a.progress.Phase = ""
		}
		a.dirty = true
	}
}

func notePhaseStart(ctx context.Context, key, detail string) {
	if a := attemptStats(ctx); a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		now := a.nowLocked()
		a.initLocked(now)
		a.startPhaseLocked(now, key, detail)
		a.maybePersistLocked(now, true)
	}
}

func notePhaseDone(ctx context.Context, key, detail string) {
	if a := attemptStats(ctx); a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		now := a.nowLocked()
		a.initLocked(now)
		a.completePhaseLocked(now, key, detail)
		a.maybePersistLocked(now, true)
	}
}

func noteResumePublication(ctx context.Context) {
	if a := attemptStats(ctx); a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		now := a.nowLocked()
		a.initLocked(now)
		a.completePrepareLocked(now)
		for _, item := range []struct{ key, detail string }{
			{"read", "Получение данных выполнено до прерывания"},
			{"restic", "Запись в Restic выполнена до прерывания"},
		} {
			phase := a.phaseLocked(item.key)
			if phase.State != domain.ProgressPending && phase.State != domain.ProgressRunning {
				continue
			}
			phase.State = domain.ProgressSkipped
			phase.Detail = item.detail
			finished := now.UTC()
			phase.FinishedAt = &finished
		}
		a.dirty = true
		a.maybePersistLocked(now, true)
	}
}

func notePublishDetail(ctx context.Context, detail string) {
	if a := attemptStats(ctx); a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		now := a.nowLocked()
		a.initLocked(now)
		phase := a.startPhaseLocked(now, "publish", detail)
		a.markProgressLocked(phase, "publish", now)
		a.dirty = true
		a.maybePersistLocked(now, true)
	}
}

func timePtr(t time.Time) *time.Time {
	utc := t.UTC()
	return &utc
}

// All update methods below are safe from transport watcher goroutines; the
// executor's hot block loop only updates counters and throttled samples.
func noteCapturePath(ctx context.Context, p string) {
	if a := attemptStats(ctx); a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		now := a.nowLocked()
		a.initLocked(now)
		value := sanitizeProgressPath(p)
		a.CapturePath = value
		a.CaptureAt = now.UTC()
		phase := a.ensureReadLocked(now)
		phase.CurrentPath = value
		a.markProgressLocked(phase, "read", now)
		a.dirty = true
		a.maybePersistLocked(now, false)
	}
}

func noteCaptureBytes(ctx context.Context, n int) {
	if a := attemptStats(ctx); a != nil && n > 0 {
		a.mu.Lock()
		defer a.mu.Unlock()
		now := a.nowLocked()
		a.initLocked(now)
		a.CaptureBytes += uint64(n)
		a.CaptureAt = now.UTC()
		phase := a.ensureReadLocked(now)
		phase.Bytes = a.CaptureBytes
		a.markProgressLocked(phase, "read", now)
		a.recordRateLocked("read", now, phase.Bytes)
		a.dirty = true
		a.maybePersistLocked(now, false)
	}
}

func noteCaptureFile(ctx context.Context) {
	if a := attemptStats(ctx); a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		now := a.nowLocked()
		a.initLocked(now)
		a.CaptureFiles++
		a.CaptureAt = now.UTC()
		phase := a.ensureReadLocked(now)
		phase.Files = a.CaptureFiles
		a.markProgressLocked(phase, "read", now)
		a.dirty = true
		a.maybePersistLocked(now, false)
	}
}

func noteAttemptDialect(ctx context.Context, d string) {
	if a := attemptStats(ctx); a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.Dialect = d
	}
}

func noteResticProgress(ctx context.Context, root string, files, bytes uint64, current []string) {
	noteResticStatus(ctx, root, files, bytes, 0, 0, current)
}

func noteResticStatus(ctx context.Context, root string, files, bytes, totalFiles, totalBytes uint64, current []string, scanFinished ...bool) {
	a := attemptStats(ctx)
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.nowLocked()
	a.initLocked(now)
	explicit := len(scanFinished) > 0
	if explicit {
		a.resticExplicit = true
	}
	changed := false
	if files > a.ResticFiles || bytes > a.ResticBytes {
		a.ResticAt = now.UTC()
		changed = true
	}
	a.ResticFiles = max(a.ResticFiles, files)
	a.ResticBytes = max(a.ResticBytes, bytes)
	for _, name := range current {
		if rel := safeResticPath(root, name, a.nameEncoding); rel != "" {
			if rel != a.ResticPath {
				a.ResticPath = rel
				a.ResticAt = now.UTC()
				changed = true
			}
			break
		}
	}
	phase := a.phaseLocked("restic")
	totalChanged := false
	if totalFiles > 0 || totalBytes > 0 {
		totalChanged = a.setTotalLocked("restic", now, totalFiles, totalBytes)
	}
	if totalChanged && a.resticScanFinished {
		a.resticScanFinished = false
	}
	if explicit && scanFinished[0] {
		a.resticScanFinished = true
	}
	if phase.State == domain.ProgressPending && (changed || totalChanged) {
		a.startPhaseLocked(now, "restic", "")
	}
	if changed || totalChanged {
		phase.Bytes = max(phase.Bytes, a.ResticBytes)
		phase.Files = max(phase.Files, a.ResticFiles)
		if a.ResticPath != "" {
			phase.CurrentPath = a.ResticPath
		}
		a.markProgressLocked(phase, "restic", now)
		a.recordRateLocked("restic", now, phase.Bytes)
		a.dirty = true
	}
	// Always evaluate freshness on status events. Identical events must be
	// able to expire stale speed/ETA (and flush the last throttled counters)
	// without inventing a new LastProgressAt.
	a.maybePersistLocked(now, false)
}

func noteResticScanFinished(ctx context.Context, totalFiles, totalBytes uint64) {
	a := attemptStats(ctx)
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.nowLocked()
	a.initLocked(now)
	phase := a.phaseLocked("restic")
	a.resticExplicit = true
	a.resticScanFinished = true
	if totalFiles > 0 || totalBytes > 0 {
		a.setTotalLocked("restic", now, totalFiles, totalBytes)
	}
	if phase.State == domain.ProgressPending {
		a.startPhaseLocked(now, "restic", "")
	}
	a.markProgressLocked(phase, "restic", now)
	a.dirty = true
	a.maybePersistLocked(now, false)
}

func noteResticSummary(ctx context.Context, summary resticSummaryData) {
	a := attemptStats(ctx)
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.nowLocked()
	a.initLocked(now)
	set := func(dst **uint64, src *uint64) {
		if src != nil {
			value := *src
			*dst = &value
		}
	}
	set(&a.progress.NewDataBytes, summary.DataAdded)
	set(&a.progress.NewDataPackedBytes, summary.DataAddedPacked)
	set(&a.progress.FilesNew, summary.FilesNew)
	set(&a.progress.FilesChanged, summary.FilesChanged)
	set(&a.progress.FilesUnmodified, summary.FilesUnmodified)
	phase := a.phaseLocked("restic")
	if phase.State == domain.ProgressPending {
		phase.State = domain.ProgressRunning
		started := now.UTC()
		phase.StartedAt = &started
		a.progress.Phase = "restic"
	}
	if summary.TotalFilesProcessed != nil {
		phase.Files = max(phase.Files, *summary.TotalFilesProcessed)
		a.ResticFiles = max(a.ResticFiles, *summary.TotalFilesProcessed)
	}
	if summary.TotalBytesProcessed != nil {
		phase.Bytes = max(phase.Bytes, *summary.TotalBytesProcessed)
		a.ResticBytes = max(a.ResticBytes, *summary.TotalBytesProcessed)
	}
	a.markProgressLocked(phase, "restic", now)
	a.ResticAt = now.UTC()
	a.dirty = true
	a.maybePersistLocked(now, false)
}

func noteVerifyTotals(ctx context.Context, totalFiles, totalBytes uint64) {
	a := attemptStats(ctx)
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.nowLocked()
	a.initLocked(now)
	phase := a.startPhaseLocked(now, "verify", "")
	a.setTotalLocked("verify", now, totalFiles, totalBytes)
	a.markProgressLocked(phase, "verify", now)
	a.dirty = true
	a.maybePersistLocked(now, false)
}

func noteVerifyEntry(ctx context.Context, files, bytes uint64, currentPath string) {
	a := attemptStats(ctx)
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.nowLocked()
	a.initLocked(now)
	phase := a.startPhaseLocked(now, "verify", "")
	phase.Files = max(phase.Files, files)
	phase.Bytes = max(phase.Bytes, bytes)
	if currentPath != "" {
		phase.CurrentPath = sanitizeProgressPath(currentPath)
	}
	a.markProgressLocked(phase, "verify", now)
	a.recordRateLocked("verify", now, phase.Bytes)
	a.dirty = true
	a.maybePersistLocked(now, false)
}

func (a *attemptProgress) failure(err error) error {
	if err == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return &scheduler.AttemptProgressError{Err: err, CaptureFiles: a.CaptureFiles, CaptureBytes: a.CaptureBytes,
		ResticFiles: a.ResticFiles, ResticBytes: a.ResticBytes, CapturePath: a.CapturePath, ResticPath: a.ResticPath,
		CaptureAt: a.CaptureAt, ResticAt: a.ResticAt, Dialect: a.Dialect}
}

func (a *attemptProgress) finish(err error, serviceStopped bool) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.nowLocked()
	a.initLocked(now)
	if a.finished {
		return
	}
	a.finished = true
	outcome := "completed"
	if err != nil {
		outcome = "failed"
		if serviceStopped {
			outcome = "interrupted"
		}
	}
	a.progress.Final = true
	a.progress.Outcome = outcome
	if err != nil {
		state := domain.ProgressFailed
		if outcome == "interrupted" {
			state = domain.ProgressInterrupted
		}
		index := -1
		if key := a.progress.Phase; key != "" {
			if i, ok := a.phaseIndex[key]; ok && a.progress.Phases[i].State == domain.ProgressRunning {
				index = i
			}
		}
		if index < 0 {
			for i := range a.progress.Phases {
				if a.progress.Phases[i].State == domain.ProgressRunning {
					index = i
					break
				}
			}
		}
		if index < 0 {
			for i := range a.progress.Phases {
				if a.progress.Phases[i].State == domain.ProgressPending {
					index = i
					break
				}
			}
		}
		if index >= 0 {
			phase := &a.progress.Phases[index]
			if phase.StartedAt == nil {
				started := now.UTC()
				phase.StartedAt = &started
			}
			phase.State = state
			phase.FinishedAt = timePtr(now)
		}
	}
	_ = a.refreshMetricsLocked(now)
	for i := range a.progress.Phases {
		a.progress.Phases[i].SpeedBPS = 0
		a.progress.Phases[i].ETASeconds = nil
	}
	a.progress.UpdatedAt = now.UTC()
	if a.persist != nil {
		a.persist(cloneProgress(a.progress))
	}
}

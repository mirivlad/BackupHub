package backup

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mirivlad/BackupHub/internal/domain"
)

const (
	progressPersistInterval = time.Second
	progressSampleInterval  = 100 * time.Millisecond
	progressRateWindow      = 10 * time.Second
	progressStaleAfter      = 10 * time.Second
	progressHeartbeatEvery  = time.Second
	progressMinSpeedSpan    = time.Second
	progressMinETASpan      = 3 * time.Second
	progressTotalStable     = 3 * time.Second
	progressPathLimit       = 4096
)

var progressPhaseKeys = []string{"prepare", "read", "restic", "verify", "publish"}

func newProgress(now time.Time) domain.BackupProgress {
	phases := make([]domain.ProgressPhase, 0, len(progressPhaseKeys))
	for _, key := range progressPhaseKeys {
		phases = append(phases, domain.ProgressPhase{Key: key, State: domain.ProgressPending})
	}
	return domain.BackupProgress{Version: domain.ProgressVersion, Phases: phases, UpdatedAt: now.UTC()}
}

type ratePoint struct {
	at    time.Time
	bytes uint64
}

// rateWindow keeps a bounded sliding window of observed counter values. It
// returns average throughput, which is smooth without hiding stalls: stale
// progress is visible through LastProgressAt independently of the rate.
type rateWindow struct {
	samples []ratePoint
}

func (r *rateWindow) observe(now time.Time, value uint64) {
	if len(r.samples) == 0 || now.Sub(r.samples[len(r.samples)-1].at) >= progressSampleInterval || now.Before(r.samples[len(r.samples)-1].at) {
		r.samples = append(r.samples, ratePoint{at: now, bytes: value})
		for len(r.samples) > 2 && now.Sub(r.samples[1].at) >= progressRateWindow {
			r.samples = r.samples[1:]
		}
		if len(r.samples) > 512 {
			r.samples = r.samples[len(r.samples)-512:]
		}
	}
}

func (r *rateWindow) speed(now time.Time, value uint64) float64 {
	if len(r.samples) == 0 {
		return 0
	}
	oldest := r.samples[0]
	if len(r.samples) > 1 && now.Sub(oldest.at) > progressRateWindow {
		oldest = r.samples[1]
	}
	elapsed := now.Sub(oldest.at)
	if elapsed < progressMinSpeedSpan || value < oldest.bytes {
		return 0
	}
	return float64(value-oldest.bytes) / elapsed.Seconds()
}

func durationSince(start *time.Time, now time.Time) time.Duration {
	if start == nil {
		return 0
	}
	return now.Sub(*start)
}

func (a *attemptProgress) setTotalLocked(key string, now time.Time, totalFiles, totalBytes uint64) bool {
	changed := false
	if totalBytes > 0 && a.wantTotalBytes[key] != totalBytes {
		a.wantTotalBytes[key] = totalBytes
		changed = true
	}
	if totalFiles > 0 && a.wantTotalFiles[key] != totalFiles {
		a.wantTotalFiles[key] = totalFiles
		changed = true
	}
	if changed || a.totalSince[key].IsZero() {
		a.totalSince[key] = now
	}
	return changed
}

func sanitizeProgressText(value string, limit int) string {
	if value == "" {
		return ""
	}
	clean := true
	count := 0
	for _, r := range value {
		if count >= limit || r < 0x20 || r == 0x7f || r == '\uFFFD' {
			clean = false
			break
		}
		count++
	}
	if clean {
		return value
	}
	value = strings.ToValidUTF8(value, "\uFFFD")
	var out strings.Builder
	out.Grow(min(len(value), limit*2))
	count = 0
	for _, r := range value {
		if count >= limit {
			out.WriteRune('…')
			break
		}
		if r < 0x20 || r == 0x7f {
			r = '?'
		}
		out.WriteRune(r)
		count++
	}
	return out.String()
}

func sanitizeProgressPath(value string) string { return sanitizeProgressText(value, progressPathLimit) }
func sanitizeProgressDetail(value string) string {
	return sanitizeProgressText(value, 256)
}

func (a *attemptProgress) refreshMetricsLocked(now time.Time) bool {
	changed := false
	for key, index := range a.phaseIndex {
		phase := &a.progress.Phases[index]
		oldSpeed, oldETA, oldPercent := phase.SpeedBPS, phase.ETASeconds, phase.Percent
		oldTotalBytes, oldTotalFiles := phase.TotalBytes, phase.TotalFiles

		active := phase.State == domain.ProgressRunning && !a.progress.Final
		fresh := phase.LastProgressAt != nil && now.Sub(*phase.LastProgressAt) <= progressStaleAfter
		speed := 0.0
		if active && fresh {
			if rate := a.rates[key]; rate != nil {
				speed = rate.speed(now, phase.Bytes)
			}
		}
		phase.SpeedBPS = speed

		wantBytes, wantFiles := a.wantTotalBytes[key], a.wantTotalFiles[key]
		trusted := false
		switch key {
		case "verify":
			trusted = wantBytes > 0 || wantFiles > 0
		case "restic":
			if a.resticExplicit {
				// Restic's scanner total is only final after Restic reports
				// scan completion; time stability alone is not proof.
				trusted = a.resticScanFinished && (wantBytes > 0 || wantFiles > 0)
			} else {
				// Compatibility path for direct tracker callers/tests without
				// an explicit scan-complete signal.
				stable := !a.totalSince[key].IsZero() && now.Sub(a.totalSince[key]) >= progressTotalStable
				trusted = (wantBytes > 0 || wantFiles > 0) && stable &&
					durationSince(phase.StartedAt, now) >= progressMinETASpan && phase.Bytes > 0
			}
		}
		if trusted && wantBytes > 0 {
			value := wantBytes
			phase.TotalBytes = &value
		} else {
			phase.TotalBytes = nil
		}
		if trusted && wantFiles > 0 {
			value := wantFiles
			phase.TotalFiles = &value
		} else {
			phase.TotalFiles = nil
		}
		phase.Percent = nil
		phase.ETASeconds = nil
		if trusted {
			if phase.TotalBytes != nil && *phase.TotalBytes > 0 {
				ratio := min(1, max(0, float64(phase.Bytes)/float64(*phase.TotalBytes)))
				phase.Percent = &ratio
				if active && fresh && speed > 0 && durationSince(phase.StartedAt, now) >= progressMinETASpan && phase.Bytes < *phase.TotalBytes {
					remaining := *phase.TotalBytes - phase.Bytes
					eta := int64(float64(remaining)/speed + 0.999)
					if eta >= 0 {
						phase.ETASeconds = &eta
					}
				}
			} else if phase.TotalFiles != nil && *phase.TotalFiles > 0 {
				ratio := min(1, max(0, float64(phase.Files)/float64(*phase.TotalFiles)))
				phase.Percent = &ratio
			}
		}
		if oldSpeed != phase.SpeedBPS || !int64PtrEqual(oldETA, phase.ETASeconds) ||
			!floatPtrEqual(oldPercent, phase.Percent) || !uintPtrEqual(oldTotalBytes, phase.TotalBytes) ||
			!uintPtrEqual(oldTotalFiles, phase.TotalFiles) {
			changed = true
		}
	}
	return changed
}

func int64PtrEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func uintPtrEqual(a, b *uint64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func floatPtrEqual(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func cloneProgress(progress domain.BackupProgress) domain.BackupProgress {
	out := progress
	out.Phases = make([]domain.ProgressPhase, len(progress.Phases))
	for i, phase := range progress.Phases {
		out.Phases[i] = phase
		if phase.StartedAt != nil {
			v := *phase.StartedAt
			out.Phases[i].StartedAt = &v
		}
		if phase.FinishedAt != nil {
			v := *phase.FinishedAt
			out.Phases[i].FinishedAt = &v
		}
		if phase.LastProgressAt != nil {
			v := *phase.LastProgressAt
			out.Phases[i].LastProgressAt = &v
		}
		if phase.TotalBytes != nil {
			v := *phase.TotalBytes
			out.Phases[i].TotalBytes = &v
		}
		if phase.TotalFiles != nil {
			v := *phase.TotalFiles
			out.Phases[i].TotalFiles = &v
		}
		if phase.Percent != nil {
			v := *phase.Percent
			out.Phases[i].Percent = &v
		}
		if phase.ETASeconds != nil {
			v := *phase.ETASeconds
			out.Phases[i].ETASeconds = &v
		}
	}
	copyUint := func(src *uint64) *uint64 {
		if src == nil {
			return nil
		}
		v := *src
		return &v
	}
	out.NewDataBytes = copyUint(progress.NewDataBytes)
	out.NewDataPackedBytes = copyUint(progress.NewDataPackedBytes)
	out.FilesNew = copyUint(progress.FilesNew)
	out.FilesChanged = copyUint(progress.FilesChanged)
	out.FilesUnmodified = copyUint(progress.FilesUnmodified)
	return out
}

func safeResticPath(root, name, encoding string) string {
	rel, err := filepath.Rel(root, name)
	if err != nil {
		return ""
	}
	rel = filepath.ToSlash(rel)
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel) {
		return ""
	}
	return safeResticRelPath(rel, encoding)
}

// safeResticRelPath decodes a physical snapshot-relative path into the original
// logical path. Incomplete synthetic directory chains are omitted instead of
// surfacing internal encoding components in progress.
func safeResticRelPath(rel, encoding string) string {
	logical, complete, err := decodePhysicalRel(encoding, rel)
	if err != nil || !complete {
		return ""
	}
	return sanitizeProgressPath(logical)
}

// watchCaptureFileProgress turns growth of a locally written dump file into
// throttled read-stage counters. It does not scan the source directory.
func watchCaptureFileProgress(ctx context.Context, path, label string) func() {
	stopped, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		var size int64
		scan := func() {
			if info, err := os.Stat(path); err == nil && info.Size() > size {
				delta := info.Size() - size
				size = info.Size()
				noteCapturePath(ctx, label)
				noteCaptureBytes(ctx, int(delta))
				noteProgress(ctx)
			}
		}
		for {
			select {
			case <-stopped:
				scan()
				return
			case <-ctx.Done():
				scan()
				return
			case <-ticker.C:
				scan()
			}
		}
	}()
	return func() {
		close(stopped)
		<-done
	}
}

type captureProgressWriter struct {
	ctx context.Context
	w   io.Writer
}

func (w captureProgressWriter) Write(b []byte) (int, error) {
	if err := context.Cause(w.ctx); err != nil {
		return 0, err
	}
	n, err := w.w.Write(b)
	if n > 0 {
		noteCaptureBytes(w.ctx, n)
		noteProgress(w.ctx)
	}
	return n, err
}

package backup

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/mirivlad/BackupHub/internal/scheduler"
)

type attemptProgressKey struct{}
type attemptProgress struct {
	CaptureFiles, CaptureBytes       uint64
	ResticFiles, ResticBytes         uint64
	CapturePath, ResticPath, Dialect string
	CaptureAt, ResticAt              time.Time
}

func attemptStats(ctx context.Context) *attemptProgress {
	p, _ := ctx.Value(attemptProgressKey{}).(*attemptProgress)
	return p
}

// All these updates run on the executor's single capture/Restic reader
// goroutine; transport watchdogs do not touch these counters.
func noteCapturePath(ctx context.Context, p string) {
	if a := attemptStats(ctx); a != nil {
		a.CapturePath = p
	}
}
func noteCaptureBytes(ctx context.Context, n int) {
	if a := attemptStats(ctx); a != nil && n > 0 {
		a.CaptureBytes += uint64(n)
		a.CaptureAt = time.Now().UTC()
	}
}
func noteCaptureFile(ctx context.Context) {
	if a := attemptStats(ctx); a != nil {
		a.CaptureFiles++
		a.CaptureAt = time.Now().UTC()
	}
}
func noteAttemptDialect(ctx context.Context, d string) {
	if a := attemptStats(ctx); a != nil {
		a.Dialect = d
	}
}
func noteResticProgress(ctx context.Context, root string, files, bytes uint64, current []string) {
	a := attemptStats(ctx)
	if a == nil {
		return
	}
	if files > a.ResticFiles || bytes > a.ResticBytes {
		a.ResticAt = time.Now().UTC()
	}
	a.ResticFiles = max(a.ResticFiles, files)
	a.ResticBytes = max(a.ResticBytes, bytes)
	for _, name := range current {
		rel, err := filepath.Rel(root, name)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../") && !filepath.IsAbs(rel) {
			a.ResticPath = filepath.ToSlash(rel)
			break
		}
	}
}
func (a *attemptProgress) failure(err error) error {
	if err == nil {
		return nil
	}
	return &scheduler.AttemptProgressError{Err: err, CaptureFiles: a.CaptureFiles, CaptureBytes: a.CaptureBytes,
		ResticFiles: a.ResticFiles, ResticBytes: a.ResticBytes, CapturePath: a.CapturePath, ResticPath: a.ResticPath,
		CaptureAt: a.CaptureAt, ResticAt: a.ResticAt, Dialect: a.Dialect}
}

package backup

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

const (
	maxLockRetries = 5
	lockRetryBase  = 15 * time.Second
	lockRetryMax   = 15 * time.Minute
	pruneRetryBase = 30 * time.Second
	pruneRetryMax  = 6 * time.Hour
)

func retryDelay(base, maximum time.Duration, attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	delay := base
	for i := 1; i < attempts && delay < maximum; i++ {
		delay *= 2
	}
	if delay > maximum {
		delay = maximum
	}
	return delay
}

func lockRetryDelay(attempts int) time.Duration {
	return retryDelay(lockRetryBase, lockRetryMax, attempts)
}

func pruneRetryDelay(attempts int) time.Duration {
	return retryDelay(pruneRetryBase, pruneRetryMax, attempts)
}

// repositorySize measures the actual on-disk bytes of repository files. It is
// deliberately independent of snapshot metadata and useful only as a
// before/after prune delta.
func repositorySize(path string) (int64, error) {
	var total int64
	err := filepath.WalkDir(path, func(current string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

func (s *Service) updateRunNotes(runID, notes string) {
	if notes == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = s.catalog.DB.ExecContext(ctx, `UPDATE schedule_runs SET notes=TRIM(CASE WHEN notes='' THEN ? ELSE notes || char(10) || ? END) WHERE id=?`, safeRetentionDetail(notes), safeRetentionDetail(notes), runID)
}

func (s *Service) updateRetentionNotes(runID, notes string) {
	if notes == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = s.catalog.DB.ExecContext(ctx, `UPDATE retention_runs SET notes=TRIM(CASE WHEN notes='' THEN ? ELSE notes || char(10) || ? END) WHERE id=?`, safeRetentionDetail(notes), safeRetentionDetail(notes), runID)
}

func (s *Service) updatePruneNotes(runID, notes string) {
	if notes == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = s.catalog.DB.ExecContext(ctx, `UPDATE prune_runs SET notes=TRIM(CASE WHEN notes='' THEN ? ELSE notes || char(10) || ? END) WHERE id=?`, safeRetentionDetail(notes), safeRetentionDetail(notes), runID)
}

func (s *Service) updateVerificationNotes(runID, notes string) {
	if notes == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = s.catalog.DB.ExecContext(ctx, `UPDATE verification_runs SET notes=TRIM(CASE WHEN notes='' THEN ? ELSE notes || char(10) || ? END) WHERE id=?`, safeRetentionDetail(notes), safeRetentionDetail(notes), runID)
}

func (s *Service) updateRestoreNotes(runID, notes string) {
	if notes == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = s.catalog.DB.ExecContext(ctx, `UPDATE restore_runs SET notes=TRIM(CASE WHEN notes='' THEN ? ELSE notes || char(10) || ? END) WHERE id=?`, safeRetentionDetail(notes), safeRetentionDetail(notes), runID)
}

// schedulePruneAfterRetention records one durable cleanup per repository after
// a retention run has actually forgotten Restic objects. Existing pending
// cleanup for the same repository is reused rather than duplicated.
func (s *Service) schedulePruneAfterRetention(ctx context.Context, repositoryID, retentionRunID, retentionTrigger string) (string, error) {
	tx, err := s.catalog.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var forgotten bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM retention_items
		WHERE run_id=? AND state IN ('done','restic_removed'))`, retentionRunID).Scan(&forgotten); err != nil {
		return "", err
	}
	if !forgotten {
		return "", nil
	}
	var existing string
	err = tx.QueryRowContext(ctx, `SELECT id FROM prune_runs
		WHERE repository_id=? AND (state IN ('queued','running') OR (state='failed' AND retry_pending=1))
		ORDER BY created_at DESC,id DESC LIMIT 1`, repositoryID).Scan(&existing)
	created := false
	pruneID := existing
	if errors.Is(err, sql.ErrNoRows) {
		pruneID, err = randomID()
		if err != nil {
			return "", err
		}
		trigger := "manual"
		if retentionTrigger == "scheduled" {
			trigger = "scheduled"
		}
		now := time.Now().UTC().Truncate(time.Millisecond).UnixMilli()
		if _, err = tx.ExecContext(ctx, `INSERT INTO prune_runs(id,repository_id,trigger,state,created_at,detail,origin,retention_run_id)
			VALUES(?,?,?,'queued',?,?,'retention',?)`,
			pruneID, repositoryID, trigger, now,
			"Автоматический prune после ротации: ожидает завершения удаления снимков.", retentionRunID); err != nil {
			return "", err
		}
		created = true
	} else if err != nil {
		return "", err
	} else {
		// Coalesce with a queued/running/pending cleanup. Mark it automatic so
		// failures retain the durable maintenance intention.
		if _, err = tx.ExecContext(ctx, `UPDATE prune_runs SET origin='retention',
			retention_run_id=COALESCE(retention_run_id,?) WHERE id=?`, retentionRunID, pruneID); err != nil {
			return "", err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE retention_runs SET prune_run_id=? WHERE id=?`, pruneID, retentionRunID); err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	if created {
		s.Audit(context.Background(), "", "storage.prune_queued", repositoryID)
	}
	s.notifyRetention()
	return pruneID, nil
}

func (s *Service) retentionChainIncomplete(ctx context.Context, repositoryID string) (bool, error) {
	var incomplete bool
	err := s.catalog.DB.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM retention_runs WHERE repository_id=? AND state IN ('queued','running')
	) OR EXISTS(
		SELECT 1 FROM retention_items i JOIN retention_runs r ON r.id=i.run_id
		WHERE r.repository_id=? AND i.state IN ('marker_removed','restic_removed')
	)`, repositoryID, repositoryID).Scan(&incomplete)
	return incomplete, err
}

func (s *Service) deferRetentionOnLock(parent context.Context, run RetentionRun, cause error) {
	if parent.Err() != nil {
		s.requeueRetentionRun(run.ID)
		return
	}
	attempts := run.Attempts
	if attempts < maxLockRetries {
		next := time.Now().UTC().Add(lockRetryDelay(attempts))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := s.catalog.DB.ExecContext(ctx, `UPDATE retention_runs SET state='queued',started_at=NULL,next_attempt_at=?,
			detail=? WHERE id=? AND state='running'`,
			next.UnixMilli(), "Репозиторий заблокирован другим процессом Restic (действующая блокировка). Операция ожидает повтора.", run.ID)
		if err == nil {
			s.notifyRetention()
			return
		}
	}
	detail := "Репозиторий остаётся заблокированным другим процессом Restic после нескольких попыток."
	if !errors.Is(cause, errResticRepositoryLocked) {
		detail = safeResticFailure(cause)
	}
	s.finishRetentionFailure(parent, run, errors.New(detail))
}

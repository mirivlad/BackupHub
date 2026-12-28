package backup

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"strings"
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

var resticPruneSizePattern = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?\s+(?:B|KiB|MiB|GiB|TiB)$`)

// parseResticPruneReport extracts only the summary values printed by Restic
// itself. These are logical repository sizes reported by "total prune" and
// are not presented as guaranteed free disk space.
func parseResticPruneReport(output []byte) (blobs *int64, size *string) {
	for _, raw := range strings.Split(string(output), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if !strings.HasPrefix(line, "total prune:") {
			continue
		}
		fields := strings.Fields(strings.TrimSpace(strings.TrimPrefix(line, "total prune:")))
		if len(fields) < 5 || fields[1] != "blobs" || fields[2] != "/" {
			continue
		}
		count, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || count < 0 {
			continue
		}
		sizeText := strings.Join(fields[3:], " ")
		if len(sizeText) > 64 || !resticPruneSizePattern.MatchString(sizeText) {
			continue
		}
		return &count, &sizeText
	}
	return nil, nil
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

// ensurePendingPruneTx creates or reuses a single open cleanup for a
// repository and links every durable unpruned retention run of that
// repository to it. It never creates a duplicate after a successful prune
// newer than the forgotten items.
func ensurePendingPruneTx(ctx context.Context, tx *sql.Tx, repositoryID, retentionRunID, retentionTrigger string) (pruneID string, created, changed bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT id FROM prune_runs
		WHERE repository_id=? AND (state IN ('queued','running') OR (state='failed' AND retry_pending=1))
		ORDER BY created_at DESC,id DESC LIMIT 1`, repositoryID).Scan(&pruneID)
	if errors.Is(err, sql.ErrNoRows) {
		pruneID, err = randomID()
		if err != nil {
			return "", false, false, err
		}
		trigger := "manual"
		if retentionTrigger == "scheduled" {
			trigger = "scheduled"
		}
		now := time.Now().UTC().Truncate(time.Millisecond).UnixMilli()
		if _, err = tx.ExecContext(ctx, `INSERT INTO prune_runs(id,repository_id,trigger,state,created_at,detail,origin,retention_run_id,repository_name)
			VALUES(?,?,?,'queued',?,?,'retention',?,(SELECT COALESCE(NULLIF(display_name,''),id) FROM storage_repositories WHERE id=?))`,
			pruneID, repositoryID, trigger, now,
			"Автоматический prune после ротации: ожидает завершения удаления снимков.", retentionRunID, repositoryID); err != nil {
			return "", false, false, err
		}
		created, changed = true, true
	} else if err != nil {
		return "", false, false, err
	} else {
		// Preserve the migration origin: a queued cleanup seeded by the v17->v18
		// upgrade must stay origin='upgrade' when startup reconciliation reuses
		// it. Only fill a missing retention link or re-tag other open cleanups.
		result, updateErr := tx.ExecContext(ctx, `UPDATE prune_runs SET origin=CASE WHEN origin='upgrade' THEN origin ELSE 'retention' END,
			retention_run_id=COALESCE(retention_run_id,?)
			WHERE id=? AND (origin NOT IN ('retention','upgrade') OR retention_run_id IS NULL)`, retentionRunID, pruneID)
		if updateErr != nil {
			return "", false, false, updateErr
		}
		if rows, _ := result.RowsAffected(); rows > 0 {
			changed = true
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE retention_runs SET prune_run_id=?
		WHERE repository_id=?
		AND (prune_run_id IS NULL OR prune_run_id<>?)
		AND EXISTS (
			SELECT 1 FROM retention_items i
			WHERE i.run_id=retention_runs.id AND i.state IN ('done','restic_removed')
			AND NOT EXISTS (
				SELECT 1 FROM prune_runs p
				WHERE p.repository_id=retention_runs.repository_id AND p.state='passed'
				AND COALESCE(p.finished_at,p.created_at) >= i.updated_at
			)
		)`, pruneID, repositoryID, pruneID)
	if err != nil {
		return "", false, false, err
	}
	if rows, _ := result.RowsAffected(); rows > 0 {
		changed = true
	}
	return pruneID, created, changed, nil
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
	pruneID, created, changed, err := ensurePendingPruneTx(ctx, tx, repositoryID, retentionRunID, retentionTrigger)
	if err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	if created {
		s.Audit(context.Background(), "", "storage.prune_queued", repositoryID)
	}
	if created || changed {
		s.notifyRetention()
	}
	return pruneID, nil
}

// reconcilePendingPrunes is idempotent: it scans the durable retention ledger
// and ensures every repository with forgotten snapshots not followed by a
// successful prune has one open cleanup/retry task. It runs at startup and
// periodically so a crash or SQLite failure between deletion and enqueue
// cannot lose the maintenance intention or create duplicates.
func (s *Service) reconcilePendingPrunes(ctx context.Context) error {
	tx, err := s.catalog.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT r.repository_id,r.id,r.trigger
		FROM retention_runs r
		WHERE r.id = (
			SELECT r2.id FROM retention_runs r2
			WHERE r2.repository_id=r.repository_id
			AND EXISTS (
				SELECT 1 FROM retention_items i
				WHERE i.run_id=r2.id AND i.state IN ('done','restic_removed')
				AND NOT EXISTS (
					SELECT 1 FROM prune_runs p
					WHERE p.repository_id=r2.repository_id AND p.state='passed'
					AND COALESCE(p.finished_at,p.created_at) >= i.updated_at
				)
			)
			ORDER BY r2.created_at DESC,r2.id DESC LIMIT 1
		)
		ORDER BY r.repository_id`)
	if err != nil {
		return err
	}
	type candidate struct{ repositoryID, runID, trigger string }
	var candidates []candidate
	seen := map[string]bool{}
	for rows.Next() {
		var item candidate
		if err = rows.Scan(&item.repositoryID, &item.runID, &item.trigger); err != nil {
			_ = rows.Close()
			return err
		}
		if !seen[item.repositoryID] {
			seen[item.repositoryID] = true
			candidates = append(candidates, item)
		}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var createdRepos []string
	changedAny := false
	for _, item := range candidates {
		_, created, changed, err := ensurePendingPruneTx(ctx, tx, item.repositoryID, item.runID, item.trigger)
		if err != nil {
			return err
		}
		if created {
			createdRepos = append(createdRepos, item.repositoryID)
		}
		if created || changed {
			changedAny = true
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	for _, repositoryID := range createdRepos {
		s.Audit(context.Background(), "", "storage.prune_queued", repositoryID)
	}
	if changedAny {
		s.notifyRetention()
	}
	return nil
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

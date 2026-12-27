package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

const retentionDiagnosticLimit = 6144

func safeRetentionDetail(detail string) string {
	detail = strings.ToValidUTF8(detail, "�")
	if len(detail) > retentionDiagnosticLimit {
		detail = detail[:retentionDiagnosticLimit]
	}
	return detail
}

// recoverRetention resumes planned deletions after an abrupt process stop.
// Deletion items are durable and every Restic operation is verified by exact
// ID, so repeating the interrupted step is safe. Automatic cleanup keeps its
// durable intention and is retried; manual prune keeps the historical
// interrupted state.
func (s *Service) recoverRetention(ctx context.Context) error {
	now := time.Now().UTC().UnixMilli()
	if _, err := s.catalog.DB.ExecContext(ctx, `UPDATE retention_runs SET state='queued',started_at=NULL,next_attempt_at=NULL,
		detail='Операция будет продолжена после перезапуска службы.' WHERE state='running'`); err != nil {
		return err
	}
	if _, err := s.catalog.DB.ExecContext(ctx, `UPDATE prune_runs SET state='queued',started_at=NULL,finished_at=NULL,
		next_attempt_at=NULL,retry_pending=0,
		detail='Служба прервала prune; очистка будет повторена автоматически.'
		WHERE state='running' AND origin IN ('retention','upgrade')`); err != nil {
		return err
	}
	if _, err := s.catalog.DB.ExecContext(ctx, `UPDATE prune_runs SET state='interrupted',finished_at=?,
		detail='Служба прервала prune при перезапуске.' WHERE state='running' AND origin='manual'`, now); err != nil {
		return err
	}
	if _, err := s.catalog.DB.ExecContext(ctx, `UPDATE prune_runs SET next_attempt_at=COALESCE(next_attempt_at,?)
		WHERE state='failed' AND retry_pending=1`, now); err != nil {
		return err
	}
	if _, err := s.catalog.DB.ExecContext(ctx, `UPDATE restore_runs SET state='interrupted',finished_at=?,
		detail='Служба прервала восстановление при перезапуске.' WHERE state='running'`, now); err != nil {
		return err
	}
	return nil
}

func (s *Service) enqueueDueRetentions(ctx context.Context) error {
	now := time.Now().UTC()
	rows, err := s.catalog.DB.QueryContext(ctx, `SELECT p.job_id FROM job_retention_policies p
		JOIN schedule_entries e ON e.id=p.job_id
		WHERE p.enabled=1 AND e.enabled=1 AND p.schedule_interval_hours>0 AND p.next_run IS NOT NULL AND p.next_run<=?
		AND NOT EXISTS(SELECT 1 FROM retention_runs r WHERE r.job_id=p.job_id AND r.state IN ('queued','running'))
		ORDER BY p.next_run,p.job_id`, now.UnixMilli())
	if err != nil {
		return err
	}
	var jobs []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		jobs = append(jobs, id)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, jobID := range jobs {
		if err = s.enqueueScheduledRetention(ctx, jobID, now); err != nil && ctx.Err() == nil {
			slog.Error("cannot queue scheduled retention", "job_id", jobID, "error", err)
		}
	}
	return nil
}

func (s *Service) enqueueScheduledRetention(ctx context.Context, jobID string, now time.Time) error {
	tx, err := s.catalog.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	sourceID, repositoryID, timezone, err := s.jobRetentionTarget(ctx, tx, jobID)
	if err != nil {
		return err
	}
	policy, next, err := loadStoredJobRetention(ctx, tx, jobID, timezone)
	if err != nil {
		return err
	}
	if !policy.Enabled || policy.ScheduleIntervalHours <= 0 || next == nil || next.After(now) {
		return nil
	}
	var active bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM retention_runs WHERE job_id=? AND state IN ('queued','running'))`, jobID).Scan(&active); err != nil {
		return err
	}
	if active {
		return nil
	}
	if _, err = s.queueRetentionRun(ctx, tx, jobID, sourceID, repositoryID, "scheduled", policy, now); err != nil {
		return err
	}
	nextRun := now.Add(time.Duration(policy.ScheduleIntervalHours) * time.Hour).Truncate(time.Millisecond).UnixMilli()
	if _, err = tx.ExecContext(ctx, `UPDATE job_retention_policies SET next_run=? WHERE job_id=?`, nextRun, jobID); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.notifyRetention()
	return nil
}

func (s *Service) maintenanceBlockedByBackup(ctx context.Context, repositoryID string) (bool, error) {
	now := time.Now().Unix()
	var blocked bool
	err := s.catalog.DB.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM schedule_repositories dest
		JOIN schedule_entries task ON task.id=dest.schedule_id
		WHERE dest.repository_id=? AND task.enabled=1 AND task.active_run_id IS NULL AND (
			EXISTS(SELECT 1 FROM backup_operations o WHERE o.schedule_id=task.id AND o.state='waiting' AND o.ready_unix<=?)
			OR ((task.manual_pending=1 OR task.next_run_unix<=?) AND NOT EXISTS(
				SELECT 1 FROM backup_operations o WHERE o.schedule_id=task.id AND o.state IN ('running','waiting')))
		)
	)`, repositoryID, now, now).Scan(&blocked)
	return blocked, err
}

type maintenanceClaim struct {
	kind, id, repositoryID string
}

func (s *Service) claimNextMaintenance(ctx context.Context) (*maintenanceClaim, func(), error) {
	type candidate struct{ id, repositoryID string }
	now := time.Now().UTC().UnixMilli()
	load := func(kind string) ([]candidate, error) {
		query := `SELECT id,repository_id FROM retention_runs
			WHERE state='queued' AND (next_attempt_at IS NULL OR next_attempt_at<=?)
			ORDER BY created_at,id`
		if kind == "prune" {
			query = `SELECT id,repository_id FROM prune_runs
				WHERE (state='queued' OR (state='failed' AND retry_pending=1))
				AND (next_attempt_at IS NULL OR next_attempt_at<=?)
				ORDER BY COALESCE(next_attempt_at,created_at),created_at,id`
		}
		rows, err := s.catalog.DB.QueryContext(ctx, query, now)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []candidate
		for rows.Next() {
			var item candidate
			if err = rows.Scan(&item.id, &item.repositoryID); err != nil {
				return nil, err
			}
			out = append(out, item)
		}
		return out, rows.Err()
	}
	for _, kind := range []string{"retention", "prune"} {
		candidates, err := load(kind)
		if err != nil {
			return nil, nil, err
		}
		for _, item := range candidates {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			blocked, err := s.maintenanceBlockedByBackup(ctx, item.repositoryID)
			if err != nil {
				return nil, nil, err
			}
			if blocked {
				continue
			}
			if kind == "prune" {
				incomplete, err := s.retentionChainIncomplete(ctx, item.repositoryID)
				if err != nil {
					return nil, nil, err
				}
				if incomplete {
					continue
				}
			}
			release, ok := s.tryRepositoryWork(item.repositoryID)
			if !ok {
				continue
			}
			var result sql.Result
			if kind == "prune" {
				result, err = s.catalog.DB.ExecContext(ctx, `UPDATE prune_runs SET state='running',started_at=COALESCE(started_at,?),
					finished_at=NULL,next_attempt_at=NULL,retry_pending=0
					WHERE id=? AND (state='queued' OR (state='failed' AND retry_pending=1))
					AND (next_attempt_at IS NULL OR next_attempt_at<=?)`, now, item.id, now)
			} else {
				result, err = s.catalog.DB.ExecContext(ctx, `UPDATE retention_runs SET state='running',started_at=COALESCE(started_at,?),
					next_attempt_at=NULL
					WHERE id=? AND state='queued' AND (next_attempt_at IS NULL OR next_attempt_at<=?)`, now, item.id, now)
			}
			if err != nil {
				release()
				return nil, nil, err
			}
			n, err := result.RowsAffected()
			if err != nil || n != 1 {
				release()
				if err != nil {
					return nil, nil, err
				}
				continue
			}
			return &maintenanceClaim{kind: kind, id: item.id, repositoryID: item.repositoryID}, release, nil
		}
	}
	return nil, nil, nil
}

func (s *Service) runRetention(ctx context.Context) {
	const parallelMaintenance = 2
	finished := make(chan struct{}, parallelMaintenance)
	var workers sync.WaitGroup
	defer workers.Wait()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	active := 0
	for ctx.Err() == nil {
		if err := s.reconcilePendingPrunes(ctx); err != nil && ctx.Err() == nil {
			slog.Error("cannot reconcile pending prune maintenance", "error", "catalog unavailable")
		}
		if err := s.enqueueDueRetentions(ctx); err != nil && ctx.Err() == nil {
			slog.Error("cannot schedule retention", "error", err)
		}
		for active < parallelMaintenance && ctx.Err() == nil {
			claim, release, err := s.claimNextMaintenance(ctx)
			if err != nil && ctx.Err() == nil {
				slog.Error("cannot claim retention maintenance", "error", err)
			}
			if claim == nil {
				break
			}
			active++
			workers.Go(func() {
				defer func() {
					release()
					finished <- struct{}{}
				}()
				if claim.kind == "prune" {
					s.executePrune(ctx, claim.id)
				} else {
					s.executeRetentionLocked(ctx, claim.id)
				}
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-finished:
			active--
		case <-ticker.C:
		case <-s.retentionWake:
		}
	}
}

func (s *Service) listResticSnapshots(ctx context.Context, repo *repository) (map[string]resticRecoverySnapshot, error) {
	raw, err := repo.run(ctx, nil, "snapshots", "--json")
	if err != nil {
		return nil, err
	}
	var list []resticRecoverySnapshot
	if err = json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("decode Restic snapshot list: %w", err)
	}
	out := make(map[string]resticRecoverySnapshot, len(list))
	for _, snap := range list {
		if !validResticID(snap.ID) {
			return nil, errors.New("Restic returned an invalid snapshot ID")
		}
		out[snap.ID] = snap
	}
	return out, nil
}

func hasTag(tags []string, tag string) bool {
	for _, value := range tags {
		if value == tag {
			return true
		}
	}
	return false
}

func validRetentionMarker(snap resticRecoverySnapshot, snapshotID string) bool {
	return validResticID(snap.ID) && hasTag(snap.Tags, "bh-commit-"+snapshotID) &&
		len(snap.Paths) == 1 && snap.Paths[0] == "/"+portableTreeFile
}

func validRetentionNative(snap resticRecoverySnapshot, sourceID, root string) bool {
	return validResticID(snap.ID) && hasTag(snap.Tags, "bh-source-"+sourceID) &&
		len(snap.Paths) == 1 && snap.Paths[0] == root && filepathCleanRoot(root)
}

func filepathCleanRoot(root string) bool {
	return strings.HasPrefix(root, "/") && !strings.ContainsAny(root, "\x00\r\n")
}

func (s *Service) forgetRetentionSnapshot(ctx context.Context, repo *repository, current map[string]resticRecoverySnapshot, id string, validate func(resticRecoverySnapshot) bool) error {
	snap, exists := current[id]
	if !exists {
		return nil
	}
	if !validate(snap) {
		return fmt.Errorf("Restic snapshot %s has unexpected tags or paths; refusing to delete", id)
	}
	if _, err := repo.run(ctx, nil, "forget", id); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errResticRepositoryLocked) {
			return err
		}
		// Re-read the exact repository state: if another interrupted attempt
		// already removed this ID, the operation is complete, not failed.
		fresh, listErr := s.listResticSnapshots(ctx, repo)
		if listErr != nil {
			if errors.Is(listErr, errResticRepositoryLocked) {
				return listErr
			}
			return err
		}
		if _, stillPresent := fresh[id]; stillPresent {
			return err
		}
		delete(current, id)
		return nil
	}
	delete(current, id)
	return nil
}

func (s *Service) updateRetentionItem(runID, snapshotID, state, detail string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := s.catalog.DB.ExecContext(ctx, `UPDATE retention_items SET state=?,detail=?,updated_at=?
		WHERE run_id=? AND snapshot_id=?`, state, safeRetentionDetail(detail), time.Now().UnixMilli(), runID, snapshotID)
	return err
}

func (s *Service) finishRetentionRun(runID, state, detail string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var deleted int
	if err := s.catalog.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM retention_items WHERE run_id=? AND state='done'`, runID).Scan(&deleted); err != nil {
		return err
	}
	_, err := s.catalog.DB.ExecContext(ctx, `UPDATE retention_runs SET state=?,finished_at=?,detail=?,deleted_count=?,next_attempt_at=NULL
		WHERE id=?`, state, time.Now().UnixMilli(), safeRetentionDetail(detail), deleted, runID)
	if err == nil {
		s.notifyRetention()
	}
	return err
}

func (s *Service) requeueRetentionRun(runID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = s.catalog.DB.ExecContext(ctx, `UPDATE retention_runs SET state='queued',started_at=NULL,next_attempt_at=NULL,
		detail='Служба остановлена; операция будет продолжена при следующем запуске.' WHERE id=? AND state='running'`, runID)
}

func (s *Service) countOrphanSourceSnapshots(ctx context.Context, repositoryID, sourceID string, current map[string]resticRecoverySnapshot) int {
	rows, err := s.catalog.DB.QueryContext(ctx, `SELECT f.restic_id,sp.manifest_ref
		FROM file_snapshots f JOIN snapshots sp ON sp.id=f.snapshot_id
		WHERE f.source_id=? AND sp.repository_id=? AND sp.state='committed'`, sourceID, repositoryID)
	if err != nil {
		return 0
	}
	known := map[string]bool{}
	for rows.Next() {
		var resticID, markerID string
		if err = rows.Scan(&resticID, &markerID); err != nil {
			_ = rows.Close()
			return 0
		}
		known[resticID] = true
		known[markerID] = true
	}
	_ = rows.Close()
	orphans := 0
	for id, snap := range current {
		if known[id] {
			continue
		}
		// Native BackupHub snapshots carry bh-source-<source> (and also
		// bh-pending). A snapshot absent from the catalog is therefore an
		// incomplete or interrupted capture and is reported, never deleted.
		if hasTag(snap.Tags, "bh-source-"+sourceID) {
			orphans++
		}
	}
	return orphans
}

func (s *Service) partialDeletionReasonFromState(ctx context.Context, snapshotID, resticID, markerID string, current map[string]resticRecoverySnapshot) (string, error) {
	_, markerPresent := current[markerID]
	_, nativePresent := current[resticID]
	switch {
	case !markerPresent && !nativePresent:
		return "манифест и данные Restic уже удалены", nil
	case !markerPresent:
		return "манифест снимка уже удалён, данные Restic ещё остаются", nil
	case !nativePresent:
		return "данные Restic уже удалены, манифест ещё остаётся", nil
	}
	var journalStarted bool
	if err := s.catalog.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM retention_items
		WHERE snapshot_id=? AND state IN ('marker_removed','restic_removed'))`, snapshotID).Scan(&journalStarted); err != nil {
		return "", err
	}
	if journalStarted {
		return "журнал фиксирует начатое удаление снимка; требуется завершить ротацию", nil
	}
	return "", nil
}

// snapshotPartialDeletionReason must be called while holding repositoryWork
// for repositoryID. It combines the durable retention journal with the actual
// Restic state to resolve crashes between forget and the state write.
func (s *Service) snapshotPartialDeletionReason(ctx context.Context, repositoryID, snapshotID, resticID, markerID string) (string, error) {
	repo, err := s.repositoryFor(ctx, repositoryID)
	if err != nil {
		return "", err
	}
	current, err := s.listResticSnapshots(ctx, repo)
	if err != nil {
		return "", err
	}
	return s.partialDeletionReasonFromState(ctx, snapshotID, resticID, markerID, current)
}

func (s *Service) retentionRunStillMatches(ctx context.Context, run RetentionRun) (bool, error) {
	sourceID, repositoryID, timezone, err := s.jobRetentionTarget(ctx, s.catalog.DB, run.JobID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if sourceID != run.SourceID || repositoryID != run.RepositoryID {
		return false, nil
	}
	policy, _, err := loadStoredJobRetention(ctx, s.catalog.DB, run.JobID, timezone)
	if err != nil {
		return false, err
	}
	return policy == run.Policy, nil
}

// executeRetention is the direct entry point used by tests and embedded
// callers. The background worker already holds repositoryWork from its claim
// and calls executeRetentionLocked without acquiring it twice.
func (s *Service) executeRetention(parent context.Context, runID string) {
	var repositoryID string
	if err := s.catalog.DB.QueryRowContext(parent, `SELECT repository_id FROM retention_runs WHERE id=?`, runID).Scan(&repositoryID); err != nil {
		return
	}
	release, ok := s.tryRepositoryWork(repositoryID)
	if !ok {
		return
	}
	defer release()
	s.executeRetentionLocked(parent, runID)
}

func (s *Service) settlePendingRetentionItems(ctx context.Context, run RetentionRun, snapshotID, detail string) error {
	_, err := s.catalog.DB.ExecContext(ctx, `UPDATE retention_items SET state='skipped',detail=?,updated_at=?
		WHERE snapshot_id=? AND run_id<>? AND state IN ('planned','marker_removed','restic_removed','failed')
		AND run_id IN (SELECT id FROM retention_runs WHERE job_id=? AND repository_id=? AND source_id=?)`,
		detail, time.Now().UnixMilli(), snapshotID, run.ID, run.JobID, run.RepositoryID, run.SourceID)
	return err
}

func (s *Service) addStartedDeletionItemsLocked(ctx context.Context, run *RetentionRun, current map[string]resticRecoverySnapshot) (int, error) {
	existing := map[string]bool{}
	for _, item := range run.Items {
		existing[item.SnapshotID] = true
	}
	rows, err := s.catalog.DB.QueryContext(ctx, `SELECT i.snapshot_id,i.restic_id,i.marker_id,i.source_id,i.committed_at,i.state
		FROM retention_items i JOIN retention_runs r ON r.id=i.run_id
		WHERE r.job_id=? AND r.repository_id=? AND r.source_id=?
		  AND i.state IN ('planned','marker_removed','restic_removed','failed')
		ORDER BY i.updated_at DESC,i.run_id DESC`, run.JobID, run.RepositoryID, run.SourceID)
	if err != nil {
		return 0, err
	}
	type ledgerIntent struct {
		snapshotID, resticID, markerID, sourceID, committedAt string
		journalStarted                                        bool
	}
	intents := map[string]*ledgerIntent{}
	order := []string{}
	for rows.Next() {
		var item ledgerIntent
		var state string
		if err = rows.Scan(&item.snapshotID, &item.resticID, &item.markerID, &item.sourceID, &item.committedAt, &state); err != nil {
			_ = rows.Close()
			return 0, err
		}
		started := state == "marker_removed" || state == "restic_removed"
		if existingIntent, ok := intents[item.snapshotID]; ok {
			started = started || existingIntent.journalStarted
			existingIntent.journalStarted = started
			continue
		}
		item.journalStarted = started
		intents[item.snapshotID] = &item
		order = append(order, item.snapshotID)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	added := 0
	now := time.Now().UnixMilli()
	for _, snapshotID := range order {
		intent := intents[snapshotID]
		if existing[snapshotID] {
			continue
		}
		var catalogRestic, catalogMarker, catalogSource, catalogAt string
		var pinned int
		err = s.catalog.DB.QueryRowContext(ctx, `SELECT f.restic_id,sp.manifest_ref,f.source_id,f.committed_at,f.pinned
			FROM file_snapshots f JOIN snapshots sp ON sp.id=f.snapshot_id
			WHERE f.snapshot_id=? AND sp.repository_id=? AND sp.state='committed'`,
			snapshotID, run.RepositoryID).Scan(&catalogRestic, &catalogMarker, &catalogSource, &catalogAt, &pinned)
		if errors.Is(err, sql.ErrNoRows) {
			if err = s.settlePendingRetentionItems(ctx, *run, snapshotID, "Снимок уже отсутствует в каталоге."); err != nil {
				return added, err
			}
			continue
		}
		if err != nil {
			return added, err
		}
		if catalogRestic != intent.resticID || catalogMarker != intent.markerID ||
			catalogSource != intent.sourceID || catalogAt != intent.committedAt {
			// Never use the mere absence of a Restic object as permission to
			// delete a catalog row whose IDs no longer match the durable journal.
			if err = s.settlePendingRetentionItems(ctx, *run, snapshotID,
				"Идентификаторы снимка не совпадают с журналом; автоматическое удаление остановлено."); err != nil {
				return added, err
			}
			continue
		}
		if pinned != 0 {
			if err = s.settlePendingRetentionItems(ctx, *run, snapshotID,
				"Снимок закреплён; отсутствие объекта Restic не разрешает удаление."); err != nil {
				return added, err
			}
			continue
		}
		_, markerPresent := current[intent.markerID]
		_, nativePresent := current[intent.resticID]
		started := intent.journalStarted || !markerPresent || !nativePresent
		if !started {
			if err = s.settlePendingRetentionItems(ctx, *run, snapshotID,
				"Снимок не затронут; удаление после изменения политики или задания не продолжается."); err != nil {
				return added, err
			}
			continue
		}
		result, err := s.catalog.DB.ExecContext(ctx, `INSERT OR IGNORE INTO retention_items
			(run_id,snapshot_id,restic_id,marker_id,source_id,committed_at,state,detail,updated_at)
			VALUES(?,?,?,?,?,?,'planned','Завершение ранее начатого удаления снимка',?)`,
			run.ID, intent.snapshotID, intent.resticID, intent.markerID, intent.sourceID, intent.committedAt, now)
		if err != nil {
			return added, err
		}
		if n, _ := result.RowsAffected(); n == 1 {
			added++
			run.Items = append(run.Items, RetentionItem{
				SnapshotID: intent.snapshotID, CommittedAt: intent.committedAt, State: "planned",
				ResticID: intent.resticID, MarkerID: intent.markerID, SourceID: intent.sourceID,
			})
		}
	}
	if added > 0 {
		run.PlannedDelete += added
		if _, err = s.catalog.DB.ExecContext(ctx, `UPDATE retention_runs SET planned_delete=planned_delete+? WHERE id=?`, added, run.ID); err != nil {
			return added, err
		}
	}
	return added, nil
}

func (s *Service) supersedeRetentionItems(runID, snapshotID, detail string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = s.catalog.DB.ExecContext(ctx, `UPDATE retention_items SET state='skipped',detail=?,updated_at=?
		WHERE snapshot_id=? AND run_id<>? AND state IN ('planned','marker_removed','restic_removed','failed')`,
		detail, time.Now().UnixMilli(), snapshotID, runID)
}

func (s *Service) executeRetentionLocked(parent context.Context, runID string) {
	ctx, cancel := context.WithTimeout(parent, 6*time.Hour)
	defer cancel()
	ctx, resticNotes := withResticNotes(ctx)
	defer func() { s.updateRetentionNotes(runID, resticNotes.String()) }()
	started := time.Now().UTC().Truncate(time.Millisecond)
	result, err := s.catalog.DB.ExecContext(ctx, `UPDATE retention_runs SET state='running',started_at=COALESCE(started_at,?),
		attempts=attempts+1,next_attempt_at=NULL WHERE id=? AND state IN ('queued','running')`, started.UnixMilli(), runID)
	if err != nil || result == nil {
		return
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return
	}
	run, err := s.loadRetentionRun(ctx, s.catalog.DB, runID)
	if err != nil {
		slog.Error("cannot load retention run", "run_id", runID, "error", "catalog unavailable")
		return
	}
	repo, err := s.repositoryFor(ctx, run.RepositoryID)
	if err != nil {
		detail := "Хранилище недоступно: " + safeResticFailure(err)
		_ = s.finishRetentionRun(run.ID, "failed", detail)
		s.Audit(context.Background(), "", "job.retention_failed", run.JobID)
		return
	}
	current, err := s.listResticSnapshots(ctx, repo)
	if err != nil {
		if errors.Is(err, errResticRepositoryLocked) {
			s.deferRetentionOnLock(parent, run, err)
			return
		}
		s.finishRetentionFailure(parent, run, errors.New("не удалось прочитать список снимков Restic: "+safeResticFailure(err)))
		return
	}
	if _, err = s.addStartedDeletionItemsLocked(ctx, &run, current); err != nil {
		s.finishRetentionFailure(parent, run, errors.New("не удалось согласовать начатые удаления в каталоге"))
		return
	}
	skipped, skippedUntouched := 0, 0
	for _, item := range run.Items {
		if item.State == "done" || item.State == "skipped" {
			if item.State == "skipped" {
				skipped++
			}
			continue
		}
		if parent.Err() != nil {
			s.requeueRetentionRun(run.ID)
			return
		}
		var resticID, markerID, sourceID, root, committedAt string
		var pinned int
		err := s.catalog.DB.QueryRowContext(ctx, `SELECT f.restic_id,sp.manifest_ref,f.source_id,f.root_path,f.committed_at,f.pinned
			FROM file_snapshots f JOIN snapshots sp ON sp.id=f.snapshot_id
			WHERE f.snapshot_id=? AND sp.repository_id=? AND sp.state='committed'`, item.SnapshotID, run.RepositoryID).
			Scan(&resticID, &markerID, &sourceID, &root, &committedAt, &pinned)
		if errors.Is(err, sql.ErrNoRows) {
			if item.State == "restic_removed" {
				_ = s.updateRetentionItem(run.ID, item.SnapshotID, "done", "Удаление завершено после сбоя.")
			} else {
				_ = s.updateRetentionItem(run.ID, item.SnapshotID, "skipped", "Снимок уже отсутствует в каталоге.")
				skipped++
			}
			continue
		}
		if err != nil {
			s.finishRetentionFailure(parent, run, fmt.Errorf("каталог снимка %s недоступен", item.SnapshotID))
			return
		}
		if resticID != item.ResticID || markerID != item.MarkerID || sourceID != item.SourceID || committedAt != item.CommittedAt {
			_ = s.updateRetentionItem(run.ID, item.SnapshotID, "failed", "Каталог снимка изменился после планирования.")
			s.finishRetentionFailure(parent, run, errors.New("каталог снимка изменился после планирования; удаление остановлено"))
			return
		}
		_, markerPresent := current[markerID]
		_, nativePresent := current[resticID]
		journalStarted := item.State == "marker_removed" || item.State == "restic_removed"
		started := journalStarted || !markerPresent || !nativePresent
		if pinned != 0 {
			detail := "Снимок закреплён после планирования; удаление отменено."
			if started {
				detail = "Снимок закреплён; отсутствие объекта Restic не разрешает удаление."
			}
			_ = s.updateRetentionItem(run.ID, item.SnapshotID, "skipped", detail)
			skipped++
			continue
		}
		if !started && (item.State == "planned" || item.State == "failed") {
			matches, matchErr := s.retentionRunStillMatches(ctx, run)
			if matchErr != nil {
				s.finishRetentionFailure(parent, run, errors.New("не удалось проверить текущую политику и назначение задания"))
				return
			}
			if !matches {
				_ = s.updateRetentionItem(run.ID, item.SnapshotID, "skipped", "Политика или задание изменены до начала удаления снимка; снимок сохранён.")
				skipped++
				skippedUntouched++
				continue
			}
		}
		if err := s.forgetRetentionSnapshot(ctx, repo, current, markerID, func(snap resticRecoverySnapshot) bool {
			return validRetentionMarker(snap, item.SnapshotID)
		}); err != nil {
			if errors.Is(err, errResticRepositoryLocked) && parent.Err() == nil {
				s.deferRetentionOnLock(parent, run, err)
				return
			}
			_ = s.updateRetentionItem(run.ID, item.SnapshotID, "failed", "Манифест: "+safeResticFailure(err))
			s.finishRetentionFailure(parent, run, fmt.Errorf("удаление манифеста снимка %s: %s", item.SnapshotID, safeResticFailure(err)))
			return
		}
		if err := s.updateRetentionItem(run.ID, item.SnapshotID, "marker_removed", ""); err != nil {
			s.finishRetentionFailure(parent, run, errors.New("ошибка записи журнала ротации после удаления манифеста"))
			return
		}
		if err := s.forgetRetentionSnapshot(ctx, repo, current, resticID, func(snap resticRecoverySnapshot) bool {
			return validRetentionNative(snap, sourceID, root)
		}); err != nil {
			if errors.Is(err, errResticRepositoryLocked) && parent.Err() == nil {
				s.deferRetentionOnLock(parent, run, err)
				return
			}
			_ = s.updateRetentionItem(run.ID, item.SnapshotID, "marker_removed", "Манифест удалён; ошибка удаления данных: "+safeResticFailure(err))
			s.finishRetentionFailure(parent, run, fmt.Errorf("удаление снимка данных %s: %s", item.SnapshotID, safeResticFailure(err)))
			return
		}
		if err := s.updateRetentionItem(run.ID, item.SnapshotID, "restic_removed", ""); err != nil {
			s.finishRetentionFailure(parent, run, errors.New("ошибка записи журнала ротации после удаления данных Restic"))
			return
		}
		if err := s.deleteSnapshotCatalog(ctx, item.SnapshotID, run.RepositoryID); err != nil {
			_ = s.updateRetentionItem(run.ID, item.SnapshotID, "restic_removed", "Данные Restic удалены; ошибка удаления записи каталога.")
			s.finishRetentionFailure(parent, run, fmt.Errorf("удаление записи каталога %s не выполнено", item.SnapshotID))
			return
		}
		if err := s.updateRetentionItem(run.ID, item.SnapshotID, "done", ""); err != nil {
			s.finishRetentionFailure(parent, run, errors.New("ошибка записи журнала ротации при завершении удаления"))
			return
		}
		s.supersedeRetentionItems(run.ID, item.SnapshotID, "Снимок удалён в другом запуске ротации.")
	}
	orphans := s.countOrphanSourceSnapshots(context.Background(), run.RepositoryID, run.SourceID, current)
	deleted := 0
	for _, item := range run.Items {
		state := item.State
		if state == "done" {
			deleted++
		}
	}
	// Reload states for items processed during this execution.
	_ = s.catalog.DB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM retention_items WHERE run_id=? AND state='done'`, run.ID).Scan(&deleted)
	_ = s.catalog.DB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM retention_items WHERE run_id=? AND state='skipped'`, run.ID).Scan(&skipped)
	notDeleted := max(0, run.PlannedDelete-deleted)
	detail := fmt.Sprintf("Удалено снимков: %d из запланированных %d (не удалено: %d).", deleted, run.PlannedDelete, notDeleted)
	if skipped > 0 {
		detail += fmt.Sprintf(" Пропущено: %d.", skipped)
	}
	if skippedUntouched > 0 {
		detail += " Нетронутые снимки сохранены из-за изменения политики или задания."
	}
	if orphans > 0 {
		detail += fmt.Sprintf(" Обнаружены неопубликованные снимки Restic: %d (автоматически не удаляются).", orphans)
	}
	if deleted > 0 {
		pruneID, pruneErr := s.schedulePruneAfterRetention(context.Background(), run.RepositoryID, run.ID, run.Trigger)
		if pruneErr != nil || pruneID == "" {
			detail += " Автоматический prune будет поставлен в очередь при сверке обслуживания."
			if pruneErr != nil {
				slog.Warn("cannot schedule automatic prune after retention", "run_id", run.ID, "error", "catalog unavailable")
			}
		} else {
			detail += " Автоматический prune поставлен в очередь (показатели очистки выполняются отдельно)."
		}
	}
	if err = s.finishRetentionRun(run.ID, "passed", detail); err != nil {
		slog.Error("cannot finish retention run", "run_id", run.ID, "error", "catalog unavailable")
	}
	s.Audit(context.Background(), "", "job.retention_completed", run.JobID)
	slog.Info("BackupHub retention finished", "run_id", run.ID, "job_id", run.JobID, "deleted", deleted, "skipped", skipped, "orphans", orphans)
}

func (s *Service) deleteSnapshotCatalog(ctx context.Context, snapshotID, repositoryID string) error {
	tx, err := s.catalog.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM verification_runs WHERE snapshot_id=?`, snapshotID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM file_snapshots WHERE snapshot_id=?`, snapshotID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM snapshots WHERE id=? AND repository_id=? AND state='committed'`, snapshotID, repositoryID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

func (s *Service) finishRetentionFailure(parent context.Context, run RetentionRun, failure error) {
	if parent.Err() != nil {
		s.requeueRetentionRun(run.ID)
		return
	}
	detail := safeRetentionDetail(failure.Error())
	if pruneID, pruneErr := s.schedulePruneAfterRetention(context.Background(), run.RepositoryID, run.ID, run.Trigger); pruneErr != nil {
		detail += " Автоматический prune будет поставлен в очередь при сверке обслуживания."
		slog.Warn("cannot schedule automatic prune after retention failure", "run_id", run.ID, "error", "catalog unavailable")
	} else if pruneID != "" {
		detail += " Автоматический prune поставлен в очередь после завершения незаконченных изменений."
	}
	_ = s.finishRetentionRun(run.ID, "failed", detail)
	s.Audit(context.Background(), "", "job.retention_failed", run.JobID)
	slog.Warn("BackupHub retention failed", "run_id", run.ID, "job_id", run.JobID, "error", detail)
}

func (s *Service) executePrune(parent context.Context, runID string) {
	ctx, cancel := context.WithTimeout(parent, 24*time.Hour)
	defer cancel()
	ctx, resticNotes := withResticNotes(ctx)
	defer func() { s.updatePruneNotes(runID, resticNotes.String()) }()
	started := time.Now().UTC().Truncate(time.Millisecond)
	result, err := s.catalog.DB.ExecContext(ctx, `UPDATE prune_runs SET state='running',started_at=COALESCE(started_at,?),
		finished_at=NULL,attempts=attempts+1,next_attempt_at=NULL,retry_pending=0
		WHERE id=? AND state IN ('queued','running')`, started.UnixMilli(), runID)
	if err != nil || result == nil {
		return
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return
	}
	var repositoryID, origin string
	var attempts int
	if err = s.catalog.DB.QueryRowContext(ctx, `SELECT repository_id,origin,attempts
		FROM prune_runs WHERE id=?`, runID).Scan(&repositoryID, &origin, &attempts); err != nil {
		return
	}
	finishWithBackground := func(state, detail string, retryPending bool, nextAttempt, reportedBlobs, reportedSize any) {
		finishCtx, finishCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer finishCancel()
		finishedAt := any(nil)
		if state != "queued" {
			finishedAt = time.Now().UnixMilli()
		}
		_, _ = s.catalog.DB.ExecContext(finishCtx, `UPDATE prune_runs SET state=?,finished_at=?,detail=?,retry_pending=?,
			next_attempt_at=?,reported_blobs=?,reported_size=? WHERE id=?`,
			state, finishedAt, safeRetentionDetail(detail), retentionBoolInt(retryPending), nextAttempt, reportedBlobs, reportedSize, runID)
	}
	repo, err := s.repositoryFor(ctx, repositoryID)
	if err != nil {
		detail := "Хранилище недоступно."
		retryPending := origin != "manual"
		var next any
		if retryPending {
			next = time.Now().UTC().Add(pruneRetryDelay(attempts)).UnixMilli()
			detail += " Повтор запланирован."
		}
		finishWithBackground("failed", detail, retryPending, next, nil, nil)
		s.Audit(context.Background(), "", "storage.prune_failed", repositoryID)
		slog.Warn("BackupHub prune failed", "run_id", runID, "repository_id", repositoryID, "error", detail)
		return
	}
	output, err := repo.run(ctx, nil, "prune", "-v")
	if err != nil {
		if parent.Err() != nil {
			if origin != "manual" {
				finishWithBackground("queued", "Служба остановила prune; очистка будет повторена автоматически.", false, nil, nil, nil)
				s.Audit(context.Background(), "", "storage.prune_interrupted", repositoryID)
			} else {
				finishWithBackground("interrupted", "Служба остановила prune. Повторите запуск после проверки состояния репозитория.", false, nil, nil, nil)
				s.Audit(context.Background(), "", "storage.prune_interrupted", repositoryID)
			}
			return
		}
		failure := safeResticFailure(err)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			failure = "Превышен лимит времени prune."
		}
		retryPending := origin != "manual"
		if origin == "manual" && errors.Is(err, errResticRepositoryLocked) && attempts < maxLockRetries {
			retryPending = true
		}
		var next any
		detail := "Restic prune не выполнен: " + strings.TrimSuffix(failure, ".") + "."
		if retryPending {
			delay := pruneRetryDelay(attempts)
			if origin == "manual" {
				delay = lockRetryDelay(attempts)
			}
			next = time.Now().UTC().Add(delay).UnixMilli()
			detail += " Повтор запланирован."
		}
		finishWithBackground("failed", detail, retryPending, next, nil, nil)
		s.Audit(context.Background(), "", "storage.prune_failed", repositoryID)
		slog.Warn("BackupHub prune failed", "run_id", runID, "repository_id", repositoryID, "error", detail)
		return
	}
	reportedBlobs, reportedSize := parseResticPruneReport(output)
	var blobsArg, sizeArg any
	reportNote := "Показатели Restic (total prune) недоступны: неизвестно."
	if reportedBlobs != nil && reportedSize != nil {
		blobsArg, sizeArg = *reportedBlobs, *reportedSize
		reportNote = fmt.Sprintf("Restic сообщил (total prune): %d блобов / %s — логический объём данных, обработанных prune; это не гарантирует освобождение места на диске.", *reportedBlobs, *reportedSize)
	}
	detail := "Restic prune завершён без ошибок. " + reportNote
	finishWithBackground("passed", detail, false, nil, blobsArg, sizeArg)
	s.Audit(context.Background(), "", "storage.prune_completed", repositoryID)
	slog.Info("BackupHub prune finished", "run_id", runID, "repository_id", repositoryID)
}

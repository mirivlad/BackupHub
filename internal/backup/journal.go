package backup

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/mirivlad/BackupHub/internal/domain"
)

type ExecutionJournalFilter struct {
	Type, State, From, To, JobID, SourceID, RepositoryID, Sort, Order string
	Limit, Offset                                                     int
}

type JournalRetentionItem struct {
	SnapshotID string `json:"snapshot_id"`
	State      string `json:"state"`
	Detail     string `json:"detail,omitempty"`
}

type ExecutionJournalItem struct {
	ID                 string                 `json:"id"`
	Type               string                 `json:"type"`
	State              string                 `json:"state"`
	Trigger            string                 `json:"trigger"`
	JobID              string                 `json:"job_id,omitempty"`
	JobName            string                 `json:"job_name,omitempty"`
	SourceID           string                 `json:"source_id,omitempty"`
	SourceName         string                 `json:"source_name,omitempty"`
	RepositoryID       string                 `json:"repository_id,omitempty"`
	RepositoryName     string                 `json:"repository_name,omitempty"`
	CreatedAt          time.Time              `json:"created_at"`
	StartedAt          *time.Time             `json:"started_at,omitempty"`
	FinishedAt         *time.Time             `json:"finished_at,omitempty"`
	DurationMS         *int64                 `json:"duration_ms,omitempty"`
	NextAttemptAt      *time.Time             `json:"next_attempt_at,omitempty"`
	Attempts           int                    `json:"attempts,omitempty"`
	RetryPending       bool                   `json:"retry_pending,omitempty"`
	Detail             string                 `json:"detail,omitempty"`
	FailureCode        string                 `json:"failure_code,omitempty"`
	FailureReason      string                 `json:"failure_reason,omitempty"`
	PlannedDelete      int                    `json:"planned_delete,omitempty"`
	DeletedCount       int                    `json:"deleted_count,omitempty"`
	NotDeleted         int                    `json:"not_deleted,omitempty"`
	SkippedCount       int                    `json:"skipped_count,omitempty"`
	FailedCount        int                    `json:"failed_count,omitempty"`
	Items              []JournalRetentionItem `json:"items,omitempty"`
	ReportedBlobs      *int64                 `json:"reported_blobs"`
	ReportedSize       *string                `json:"reported_size"`
	Origin             string                 `json:"origin,omitempty"`
	RetentionRunID     string                 `json:"retention_run_id,omitempty"`
	RetentionJobID     string                 `json:"retention_job_id,omitempty"`
	PruneRunID         string                 `json:"prune_run_id,omitempty"`
	PruneState         string                 `json:"prune_state,omitempty"`
	PruneReportedBlobs *int64                 `json:"prune_reported_blobs"`
	PruneReportedSize  *string                `json:"prune_reported_size"`
	PruneAttempts      int                    `json:"prune_attempts,omitempty"`
	SnapshotID         string                 `json:"snapshot_id,omitempty"`
	Selection          string                 `json:"selection,omitempty"`
	Files              *int64                 `json:"files,omitempty"`
	Bytes              *int64                 `json:"bytes,omitempty"`
	Progress           *float64               `json:"progress,omitempty"`
	Notes              string                 `json:"notes,omitempty"`
	OperationID        string                 `json:"operation_id,omitempty"`
	Kind               string                 `json:"kind,omitempty"`
	SnapshotAvailable  bool                   `json:"snapshot_available,omitempty"`
	BackupProgress     *domain.BackupProgress `json:"backup_progress,omitempty"`
}

type ExecutionJournalPage struct {
	Items  []ExecutionJournalItem `json:"items"`
	Total  int                    `json:"total"`
	Limit  int                    `json:"limit"`
	Offset int                    `json:"offset"`
}

const journalCTE = `WITH journal(
 type,id,state,trigger,job_id,job_name,source_id,source_name,repository_id,repository_name,
 created_ms,started_ms,finished_ms,next_attempt_ms,attempts,retry_pending,
 detail,failure_code,failure_reason,planned_delete,deleted_count,not_deleted,skipped_count,failed_count,
 reported_blobs,reported_size,origin,retention_run_id,retention_job_id,prune_run_id,prune_state,prune_reported_blobs,prune_reported_size,prune_attempts,
 snapshot_id,selection,files,bytes,progress,notes,operation_id,kind,progress_json
) AS (
 SELECT 'backup',r.id,
  CASE
   WHEN r.state='queued' THEN 'waiting'
   WHEN r.state='completed' THEN 'passed'
   WHEN r.state='completed_with_warnings' THEN 'partial'
   WHEN r.state='failed' THEN 'failed'
   WHEN r.state='cancelled' THEN 'cancelled'
   WHEN r.state='interrupted' THEN 'interrupted'
   WHEN r.finished_at IS NOT NULL OR COALESCE(r.failure_code,'')<>'' THEN 'failed'
   ELSE 'running'
  END,
  COALESCE(o.trigger,''),
  r.schedule_id,r.job_name,
  r.source_id,r.source_name,
  r.repository_id,COALESCE(NULLIF(r.repository_name,''),r.repository_id),
  CAST((julianday(r.started_at)-2440587.5)*86400000 AS INTEGER),
  CAST((julianday(r.started_at)-2440587.5)*86400000 AS INTEGER),
  CASE WHEN r.finished_at IS NOT NULL THEN CAST((julianday(r.finished_at)-2440587.5)*86400000 AS INTEGER) END,
  NULL,
  COALESCE(r.attempt,1),
  0,
  COALESCE(r.failure_detail,''),
  COALESCE(r.failure_code,''),
  COALESCE(r.failure_detail,''),
  0,0,0,0,0,NULL,NULL,'','','','','',NULL,NULL,0,
  COALESCE(r.snapshot_id,''),'',NULL,NULL,NULL,COALESCE(r.notes,''),COALESCE(r.operation_id,''),'backup',COALESCE(r.progress_json,'')
 FROM schedule_runs r
 LEFT JOIN backup_operations o ON o.id=r.operation_id
 UNION ALL
 SELECT 'backup','waiting:' || o.id,
  'waiting',o.trigger,
  o.schedule_id,COALESCE(last.job_name,''),
  COALESCE(last.source_id,''),COALESCE(last.source_name,''),
  COALESCE(last.repository_id,''),COALESCE(NULLIF(last.repository_name,''),last.repository_id,''),
  CASE WHEN last.finished_at IS NOT NULL
    THEN CAST((julianday(last.finished_at)-2440587.5)*86400000 AS INTEGER)
    ELSE o.requested_unix*1000 END,
  NULL,
  NULL,
  CASE WHEN o.ready_unix IS NOT NULL THEN o.ready_unix*1000 END,
  COALESCE(o.attempt,0),
  1,
  'Ожидает следующую попытку после ошибки.',
  '',
  '',
  0,0,0,0,0,NULL,NULL,'','','','','',NULL,NULL,0,
  '','',NULL,NULL,NULL,'',o.id,'backup',''
 FROM backup_operations o
 LEFT JOIN schedule_runs last ON last.id=o.last_run_id
 WHERE o.state='waiting'
 UNION ALL
 SELECT 'retention',r.id,
  CASE
   WHEN r.state='queued' THEN 'waiting'
   WHEN r.state='running' THEN 'running'
   WHEN r.state='passed' AND r.planned_delete>r.deleted_count THEN 'partial'
   WHEN r.state='passed' THEN 'passed'
   WHEN r.state='failed' AND r.deleted_count>0 AND r.deleted_count<r.planned_delete THEN 'partial'
   WHEN r.state='failed' THEN 'failed'
   WHEN r.state='interrupted' THEN 'interrupted'
   ELSE r.state
  END,
  r.trigger,
  r.job_id,r.job_name,
  r.source_id,r.source_name,
  r.repository_id,COALESCE(NULLIF(r.repository_name,''),r.repository_id),
  r.created_at,r.started_at,r.finished_at,r.next_attempt_at,r.attempts,
  CASE WHEN r.state='queued' AND r.next_attempt_at IS NOT NULL THEN 1 ELSE 0 END,
  COALESCE(r.detail,''),'',
  CASE WHEN r.state IN ('failed','interrupted') THEN r.detail ELSE '' END,
  r.planned_delete,r.deleted_count,MAX(0,r.planned_delete-r.deleted_count),
  (SELECT COUNT(*) FROM retention_items i WHERE i.run_id=r.id AND i.state='skipped'),
  (SELECT COUNT(*) FROM retention_items i WHERE i.run_id=r.id AND i.state='failed'),
  NULL,NULL,COALESCE(p.origin,''),'','',
  COALESCE(r.prune_run_id,''),COALESCE(p.state,''),p.reported_blobs,p.reported_size,COALESCE(p.attempts,0),
  '', '',NULL,NULL,NULL,COALESCE(r.notes,''),'','retention',''
 FROM retention_runs r
 LEFT JOIN prune_runs p ON p.id=r.prune_run_id
 UNION ALL
 SELECT 'prune',p.id,
  CASE
   WHEN p.state='queued' THEN 'waiting'
   WHEN p.state='running' THEN 'running'
   WHEN p.state='passed' THEN 'passed'
   WHEN p.state='failed' THEN 'failed'
   WHEN p.state='interrupted' THEN 'interrupted'
   ELSE p.state
  END,
  p.trigger,
  COALESCE(rr.job_id,''),COALESCE(rr.job_name,''),
  COALESCE(rr.source_id,''),COALESCE(rr.source_name,''),
  p.repository_id,COALESCE(NULLIF(p.repository_name,''),p.repository_id),
  p.created_at,p.started_at,p.finished_at,p.next_attempt_at,p.attempts,p.retry_pending,
  COALESCE(p.detail,''),'',
  CASE WHEN p.state IN ('failed','interrupted') THEN p.detail ELSE '' END,
  0,0,0,0,0,
  p.reported_blobs,p.reported_size,p.origin,COALESCE(p.retention_run_id,''),
  COALESCE(rr.job_id,''),
  '','',NULL,NULL,0,
  '','',NULL,NULL,NULL,COALESCE(p.notes,''),'','prune',''
 FROM prune_runs p
 LEFT JOIN retention_runs rr ON rr.id=p.retention_run_id
 UNION ALL
 SELECT CASE WHEN v.kind='restore' THEN 'restore' ELSE 'check' END,v.id,
  CASE
   WHEN v.state='queued' THEN 'waiting'
   WHEN v.state='running' THEN 'running'
   WHEN v.state='passed' THEN 'passed'
   WHEN v.state='failed' THEN 'failed'
   WHEN v.state='interrupted' THEN 'interrupted'
   ELSE v.state
  END,
  COALESCE(v.trigger,''),
  v.job_id,v.job_name,
  v.source_id,v.source_name,
  v.repository_id,COALESCE(NULLIF(v.repository_name,''),v.repository_id),
  v.queued_at,v.started_at,v.finished_at,v.next_attempt_at,v.attempts,
  CASE WHEN v.state='queued' AND v.next_attempt_at IS NOT NULL THEN 1 ELSE 0 END,
  COALESCE(v.detail,''),'',
  CASE WHEN v.state IN ('failed','interrupted') THEN v.detail ELSE '' END,
  0,0,0,0,0,NULL,NULL,'','','','','',NULL,NULL,0,
  COALESCE(v.snapshot_id,''),v.selection,v.files,v.bytes,v.progress,COALESCE(v.notes,''),'',v.kind,''
 FROM verification_runs v
 UNION ALL
 SELECT 'restore',rr.id,
  CASE
   WHEN rr.state='queued' THEN 'waiting'
   WHEN rr.state='running' THEN 'running'
   WHEN rr.state='passed' THEN 'passed'
   WHEN rr.state='failed' THEN 'failed'
   WHEN rr.state='interrupted' THEN 'interrupted'
   ELSE rr.state
  END,
  rr.trigger,
  rr.job_id,rr.job_name,
  rr.source_id,rr.source_name,
  rr.repository_id,COALESCE(NULLIF(rr.repository_name,''),rr.repository_id),
  rr.created_at,rr.started_at,rr.finished_at,NULL,1,0,
  COALESCE(rr.detail,''),'',
  CASE WHEN rr.state IN ('failed','interrupted') THEN rr.detail ELSE '' END,
  0,0,0,0,0,NULL,NULL,'','','','','',NULL,NULL,0,
  rr.snapshot_id,rr.selection,
  CASE WHEN rr.files>0 THEN rr.files END,
  CASE WHEN rr.bytes>0 THEN rr.bytes END,
  NULL,COALESCE(rr.notes,''),'','restore_directory',''
 FROM restore_runs rr
)`

var journalTypes = map[string]bool{"backup": true, "retention": true, "prune": true, "check": true, "restore": true}
var journalStates = map[string]bool{"waiting": true, "running": true, "partial": true, "passed": true, "failed": true, "interrupted": true, "cancelled": true}
var journalSorts = map[string]bool{"time": true, "type": true, "state": true, "duration": true}

func safeJournalText(value string) string {
	safe := strings.ToValidUTF8(value, "?")
	for _, marker := range []string{"restic forget", "restic prune:", "restic check:", "restic backup", "restic snapshots:", "restic unlock", "restic dump", "restic ls", "exit status", "--password", "restic.key"} {
		if strings.Contains(safe, marker) {
			return "Операция Restic завершилась с ошибкой."
		}
	}
	return safe
}

func (s *Service) ExecutionJournal(ctx context.Context, filter ExecutionJournalFilter) (ExecutionJournalPage, error) {
	page := ExecutionJournalPage{Items: []ExecutionJournalItem{}, Limit: filter.Limit, Offset: filter.Offset}
	if filter.Limit == 0 {
		filter.Limit = 50
	}
	if filter.Limit < 1 || filter.Limit > 100 || filter.Offset < 0 {
		return page, errors.New("invalid journal pagination")
	}
	if filter.Type != "" && !journalTypes[filter.Type] {
		return page, errors.New("invalid journal type filter")
	}
	if filter.State != "" && !journalStates[filter.State] {
		return page, errors.New("invalid journal state filter")
	}
	if filter.Sort == "" {
		filter.Sort = "time"
	}
	if !journalSorts[filter.Sort] {
		return page, errors.New("invalid journal sort")
	}
	if filter.Order == "" {
		filter.Order = "desc"
	}
	if filter.Order != "asc" && filter.Order != "desc" {
		return page, errors.New("invalid journal order")
	}
	for _, id := range []string{filter.JobID, filter.SourceID, filter.RepositoryID} {
		if id != "" && !safeID(id) {
			return page, errors.New("invalid journal identifier filter")
		}
	}
	where := ""
	args := []any{}
	add := func(condition string, value any) {
		if len(args) == 0 {
			where += " WHERE "
		} else {
			where += " AND "
		}
		where += condition
		args = append(args, value)
	}
	if filter.Type != "" {
		add("type=?", filter.Type)
	}
	if filter.State != "" {
		add("state=?", filter.State)
	}
	if filter.From != "" {
		at, err := time.Parse(time.RFC3339Nano, filter.From)
		if err != nil {
			return page, errors.New("invalid journal from date")
		}
		add("COALESCE(started_ms,created_ms)>=?", at.UnixMilli())
	}
	if filter.To != "" {
		at, err := time.Parse(time.RFC3339Nano, filter.To)
		if err != nil {
			return page, errors.New("invalid journal to date")
		}
		add("COALESCE(started_ms,created_ms)<?", at.UnixMilli())
	}
	if filter.JobID != "" {
		add("job_id=?", filter.JobID)
	}
	if filter.SourceID != "" {
		add("source_id=?", filter.SourceID)
	}
	if filter.RepositoryID != "" {
		add("repository_id=?", filter.RepositoryID)
	}
	orderExpr := "COALESCE(started_ms,created_ms)"
	switch filter.Sort {
	case "type":
		orderExpr = "type"
	case "state":
		orderExpr = "state"
	case "duration":
		orderExpr = "CASE WHEN finished_ms IS NOT NULL AND started_ms IS NOT NULL THEN finished_ms-started_ms END"
	}
	tx, err := s.catalog.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	if err = tx.QueryRowContext(ctx, journalCTE+" SELECT COUNT(*) FROM journal"+where, args...).Scan(&page.Total); err != nil {
		return page, err
	}
	query := journalCTE + ` SELECT type,id,state,trigger,job_id,job_name,source_id,source_name,repository_id,repository_name,
		created_ms,started_ms,finished_ms,next_attempt_ms,attempts,retry_pending,
		detail,failure_code,failure_reason,planned_delete,deleted_count,not_deleted,skipped_count,failed_count,
		reported_blobs,reported_size,origin,retention_run_id,retention_job_id,prune_run_id,prune_state,prune_reported_blobs,prune_reported_size,prune_attempts,
		snapshot_id,selection,files,bytes,progress,notes,operation_id,kind,progress_json,
		CASE WHEN journal.snapshot_id<>'' AND EXISTS(
			SELECT 1 FROM snapshots WHERE snapshots.id=journal.snapshot_id AND snapshots.state='committed'
		) THEN 1 ELSE 0 END
		FROM journal` + where + ` ORDER BY ` + orderExpr + ` ` + strings.ToUpper(filter.Order) + ` NULLS LAST,
		COALESCE(started_ms,created_ms) DESC,type ASC,id ASC LIMIT ? OFFSET ?`
	rows, err := tx.QueryContext(ctx, query, append(args, filter.Limit, filter.Offset)...)
	if err != nil {
		return page, err
	}
	var retentionIDs []string
	for rows.Next() {
		var item ExecutionJournalItem
		var created, started, finished, nextAttempt, reportedBlobs, pruneReportedBlobs, files, bytes sql.NullInt64
		var reportedSize, pruneReportedSize sql.NullString
		var progress sql.NullFloat64
		var progressJSON string
		var retry, snapshotAvailable int
		if err = rows.Scan(&item.Type, &item.ID, &item.State, &item.Trigger, &item.JobID, &item.JobName,
			&item.SourceID, &item.SourceName, &item.RepositoryID, &item.RepositoryName,
			&created, &started, &finished, &nextAttempt, &item.Attempts, &retry,
			&item.Detail, &item.FailureCode, &item.FailureReason,
			&item.PlannedDelete, &item.DeletedCount, &item.NotDeleted, &item.SkippedCount, &item.FailedCount,
			&reportedBlobs, &reportedSize, &item.Origin, &item.RetentionRunID, &item.RetentionJobID, &item.PruneRunID, &item.PruneState, &pruneReportedBlobs, &pruneReportedSize, &item.PruneAttempts,
			&item.SnapshotID, &item.Selection, &files, &bytes, &progress, &item.Notes, &item.OperationID, &item.Kind, &progressJSON, &snapshotAvailable); err != nil {
			rows.Close()
			return page, err
		}
		item.RetryPending = retry != 0
		item.SnapshotAvailable = snapshotAvailable != 0
		item.CreatedAt = time.UnixMilli(created.Int64).UTC()
		if started.Valid {
			at := time.UnixMilli(started.Int64).UTC()
			item.StartedAt = &at
		}
		if finished.Valid {
			at := time.UnixMilli(finished.Int64).UTC()
			item.FinishedAt = &at
			if started.Valid {
				elapsed := max(int64(0), finished.Int64-started.Int64)
				item.DurationMS = &elapsed
			}
		}
		if nextAttempt.Valid {
			at := time.UnixMilli(nextAttempt.Int64).UTC()
			item.NextAttemptAt = &at
		}
		if reportedBlobs.Valid {
			value := reportedBlobs.Int64
			item.ReportedBlobs = &value
		}
		if reportedSize.Valid {
			value := reportedSize.String
			item.ReportedSize = &value
		}
		if pruneReportedBlobs.Valid {
			value := pruneReportedBlobs.Int64
			item.PruneReportedBlobs = &value
		}
		if pruneReportedSize.Valid {
			value := pruneReportedSize.String
			item.PruneReportedSize = &value
		}
		if files.Valid {
			value := files.Int64
			item.Files = &value
		}
		if bytes.Valid {
			value := bytes.Int64
			item.Bytes = &value
		}
		if progress.Valid {
			value := progress.Float64
			item.Progress = &value
		}
		item.BackupProgress = domain.ParseProgress(progressJSON)
		item.Detail = safeJournalText(item.Detail)
		item.FailureReason = safeJournalText(item.FailureReason)
		item.Notes = safeJournalText(item.Notes)
		if item.Type == "retention" {
			retentionIDs = append(retentionIDs, item.ID)
		}
		page.Items = append(page.Items, item)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return page, err
	}
	if len(retentionIDs) > 0 {
		itemsByRun := map[string][]JournalRetentionItem{}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(retentionIDs)), ",")
		args := make([]any, len(retentionIDs))
		for i, id := range retentionIDs {
			args[i] = id
		}
		itemRows, err := tx.QueryContext(ctx, `SELECT run_id,snapshot_id,state,detail FROM retention_items
			WHERE run_id IN (`+placeholders+`) ORDER BY run_id,committed_at DESC,snapshot_id DESC`, args...)
		if err != nil {
			return page, err
		}
		for itemRows.Next() {
			var runID string
			var item JournalRetentionItem
			if err = itemRows.Scan(&runID, &item.SnapshotID, &item.State, &item.Detail); err != nil {
				_ = itemRows.Close()
				return page, err
			}
			item.Detail = safeJournalText(item.Detail)
			itemsByRun[runID] = append(itemsByRun[runID], item)
		}
		if err = errors.Join(itemRows.Err(), itemRows.Close()); err != nil {
			return page, err
		}
		for i := range page.Items {
			if page.Items[i].Type == "retention" {
				page.Items[i].Items = itemsByRun[page.Items[i].ID]
				if page.Items[i].Items == nil {
					page.Items[i].Items = []JournalRetentionItem{}
				}
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return page, err
	}
	return page, nil
}

package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"syscall"
	"time"

	"github.com/mirivlad/BackupHub/internal/domain"
	"github.com/mirivlad/BackupHub/internal/storagehelper"
)

const retentionHistoryLimit = 20

var (
	ErrRetentionBusy     = errors.New("для задания уже выполняется ротация хранения")
	ErrRetentionDisabled = errors.New("политика хранения выключена; включите её явно")
	ErrRetentionInvalid  = errors.New("некорректная политика хранения")
	ErrPruneBusy         = errors.New("для этого хранилища уже выполняется обслуживание")
	ErrSnapshotBusy      = errors.New("хранилище снимка занято другой операцией; повторите позже")
	ErrSnapshotPartial   = errors.New("снимок частично удалён и не может быть закреплён как полноценная копия")
	ErrRetentionRunning  = errors.New("ротация хранения выполняется; дождитесь её завершения")
)

// JobRetention is both the stored policy and the API payload. Enabled=false is
// the explicit no-delete mode: all existing snapshots are preserved.
type JobRetention struct {
	Enabled               bool   `json:"enabled"`
	KeepLast              int    `json:"keep_last"`
	DailyDays             int    `json:"daily_days"`
	WeeklyWeeks           int    `json:"weekly_weeks"`
	MonthlyMonths         int    `json:"monthly_months"`
	YearlyYears           int    `json:"yearly_years"`
	MinAgeDays            int    `json:"min_age_days"`
	Timezone              string `json:"timezone"`
	ScheduleIntervalHours int    `json:"schedule_interval_hours"`
}

type RetentionPreviewItem struct {
	SnapshotID   string   `json:"snapshot_id"`
	CommittedAt  string   `json:"committed_at"`
	Verification string   `json:"verification"`
	Pinned       bool     `json:"pinned"`
	Action       string   `json:"action"`
	Reason       string   `json:"reason"`
	Reasons      []string `json:"reasons,omitempty"`
}

type RetentionPreview struct {
	Policy            JobRetention           `json:"policy"`
	Keep              []RetentionPreviewItem `json:"keep"`
	Delete            []RetentionPreviewItem `json:"delete"`
	Excluded          []RetentionPreviewItem `json:"excluded"`
	ExcludedOtherJobs int                    `json:"excluded_other_jobs"`
}

type RetentionItem struct {
	SnapshotID  string `json:"snapshot_id"`
	CommittedAt string `json:"committed_at"`
	State       string `json:"state"`
	Detail      string `json:"detail"`
	ResticID    string `json:"-"`
	MarkerID    string `json:"-"`
	SourceID    string `json:"-"`
}

type RetentionRun struct {
	ID                 string          `json:"id"`
	JobID              string          `json:"job_id"`
	RepositoryID       string          `json:"repository_id"`
	SourceID           string          `json:"source_id"`
	Trigger            string          `json:"trigger"`
	State              string          `json:"state"`
	Policy             JobRetention    `json:"policy"`
	CreatedAt          time.Time       `json:"created_at"`
	StartedAt          *time.Time      `json:"started_at,omitempty"`
	FinishedAt         *time.Time      `json:"finished_at,omitempty"`
	NextAttemptAt      *time.Time      `json:"next_attempt_at,omitempty"`
	Attempts           int             `json:"attempts,omitempty"`
	PlannedDelete      int             `json:"planned_delete"`
	DeletedCount       int             `json:"deleted_count"`
	NotDeleted         int             `json:"not_deleted"`
	SkippedCount       int             `json:"skipped_count"`
	FailedCount        int             `json:"failed_count"`
	Detail             string          `json:"detail"`
	Notes              string          `json:"notes,omitempty"`
	PruneRunID         string          `json:"prune_run_id,omitempty"`
	PruneState         string          `json:"prune_state,omitempty"`
	PruneOrigin        string          `json:"prune_origin,omitempty"`
	PruneReportedBlobs *int64          `json:"prune_reported_blobs"`
	PruneReportedSize  *string         `json:"prune_reported_size"`
	PruneAttempts      int             `json:"prune_attempts,omitempty"`
	PruneNextAttemptAt *time.Time      `json:"prune_next_attempt_at,omitempty"`
	Items              []RetentionItem `json:"items"`
}

type JobRetentionStatus struct {
	JobID        string           `json:"job_id"`
	Policy       JobRetention     `json:"policy"`
	NextRun      *time.Time       `json:"next_run,omitempty"`
	Preview      RetentionPreview `json:"preview"`
	Runs         []RetentionRun   `json:"runs"`
	SpaceWarning string           `json:"space_warning,omitempty"`
	LastError    string           `json:"last_error,omitempty"`
}

type PruneRun struct {
	ID             string     `json:"id"`
	RepositoryID   string     `json:"repository_id"`
	Trigger        string     `json:"trigger"`
	Origin         string     `json:"origin"`
	RetentionRunID string     `json:"retention_run_id,omitempty"`
	State          string     `json:"state"`
	CreatedAt      time.Time  `json:"created_at"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	NextAttemptAt  *time.Time `json:"next_attempt_at,omitempty"`
	Attempts       int        `json:"attempts,omitempty"`
	RetryPending   bool       `json:"retry_pending,omitempty"`
	ReportedBlobs  *int64     `json:"reported_blobs"`
	ReportedSize   *string    `json:"reported_size"`
	Detail         string     `json:"detail"`
	Notes          string     `json:"notes,omitempty"`
}

type retentionQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type retentionCandidate struct {
	SnapshotID      string
	ResticID        string
	MarkerID        string
	SourceID        string
	CommittedAt     string
	Verification    string
	Pinned          bool
	PartialDeletion bool
	At              time.Time
	Verified        bool
}

type retentionPlan struct {
	Preview RetentionPreview
	Delete  []retentionCandidate
}

func normalizeRetentionPolicy(in JobRetention, fallbackTimezone string) (JobRetention, error) {
	if in.Timezone == "" {
		in.Timezone = fallbackTimezone
	}
	if in.Timezone == "" {
		in.Timezone = "UTC"
	}
	if len(in.Timezone) > 100 || strings.ContainsAny(in.Timezone, "\x00\r\n") {
		return in, fmt.Errorf("%w: недопустимый часовой пояс", ErrRetentionInvalid)
	}
	if _, err := time.LoadLocation(in.Timezone); err != nil {
		return in, fmt.Errorf("%w: неизвестный часовой пояс", ErrRetentionInvalid)
	}
	if in.KeepLast < 0 || in.KeepLast > 10000 ||
		in.DailyDays < 0 || in.DailyDays > 36500 ||
		in.WeeklyWeeks < 0 || in.WeeklyWeeks > 5200 ||
		in.MonthlyMonths < 0 || in.MonthlyMonths > 1200 ||
		in.YearlyYears < 0 || in.YearlyYears > 200 ||
		in.MinAgeDays < 0 || in.MinAgeDays > 36500 ||
		in.ScheduleIntervalHours < 0 || in.ScheduleIntervalHours > 8760 {
		return in, fmt.Errorf("%w: значение вне допустимого диапазона", ErrRetentionInvalid)
	}
	return in, nil
}

func retentionDomainPolicy(policy JobRetention) domain.RetentionPolicy {
	return domain.RetentionPolicy{
		KeepLast:      policy.KeepLast,
		DailyDays:     policy.DailyDays,
		WeeklyWeeks:   policy.WeeklyWeeks,
		MonthlyMonths: policy.MonthlyMonths,
		YearlyYears:   policy.YearlyYears,
		MinAge:        time.Duration(policy.MinAgeDays) * 24 * time.Hour,
		Timezone:      policy.Timezone,
		RetainAll:     !policy.Enabled,
	}
}

func (s *Service) jobRetentionTarget(ctx context.Context, q retentionQueryer, jobID string) (sourceID, repositoryID, timezone string, err error) {
	if !safeID(jobID) {
		return "", "", "", errors.New("invalid job ID")
	}
	err = q.QueryRowContext(ctx, `SELECT e.dataset_id,COALESCE(sr.repository_id,'primary'),COALESCE(p.timezone,'UTC')
		FROM schedule_entries e
		LEFT JOIN schedule_repositories sr ON sr.schedule_id=e.id
		LEFT JOIN schedule_profiles p ON p.id=e.profile_id
		WHERE e.id=? AND e.kind='backup'`, jobID).Scan(&sourceID, &repositoryID, &timezone)
	return
}

func loadStoredJobRetention(ctx context.Context, q retentionQueryer, jobID, fallbackTimezone string) (JobRetention, *time.Time, error) {
	policy := JobRetention{Timezone: fallbackTimezone}
	if policy.Timezone == "" {
		policy.Timezone = "UTC"
	}
	var enabled, keepLast, daily, weekly, monthly, yearly, minAge, interval int
	var next sql.NullInt64
	var timezone string
	err := q.QueryRowContext(ctx, `SELECT enabled,keep_last,daily_days,weekly_weeks,monthly_months,yearly_years,min_age_days,timezone,schedule_interval_hours,next_run
		FROM job_retention_policies WHERE job_id=?`, jobID).Scan(
		&enabled, &keepLast, &daily, &weekly, &monthly, &yearly, &minAge, &timezone, &interval, &next)
	if errors.Is(err, sql.ErrNoRows) {
		return policy, nil, nil
	}
	if err != nil {
		return policy, nil, err
	}
	policy = JobRetention{
		Enabled: enabled != 0, KeepLast: keepLast, DailyDays: daily, WeeklyWeeks: weekly,
		MonthlyMonths: monthly, YearlyYears: yearly, MinAgeDays: minAge, Timezone: timezone,
		ScheduleIntervalHours: interval,
	}
	var nextAt *time.Time
	if next.Valid {
		value := time.UnixMilli(next.Int64).UTC()
		nextAt = &value
	}
	return policy, nextAt, nil
}

func (s *Service) retentionCandidates(ctx context.Context, q retentionQueryer, jobID, sourceID, repositoryID string) ([]retentionCandidate, []RetentionPreviewItem, int, error) {
	rows, err := q.QueryContext(ctx, `SELECT f.snapshot_id,f.restic_id,sp.manifest_ref,f.source_id,f.committed_at,f.verification,f.pinned,f.run_id,r.schedule_id,
		EXISTS(SELECT 1 FROM retention_items ri WHERE ri.snapshot_id=f.snapshot_id AND ri.state IN ('marker_removed','restic_removed'))
		FROM file_snapshots f
		JOIN snapshots sp ON sp.id=f.snapshot_id
		LEFT JOIN schedule_runs r ON r.id=f.run_id
		WHERE sp.state='committed' AND f.source_id=? AND sp.repository_id=?
		ORDER BY f.committed_at DESC,f.snapshot_id DESC`, sourceID, repositoryID)
	if err != nil {
		return nil, nil, 0, err
	}
	defer rows.Close()
	candidates := []retentionCandidate{}
	excluded := []RetentionPreviewItem{}
	excludedOtherJobs := 0
	for rows.Next() {
		var item retentionCandidate
		var pinned, partial int
		var runID, scheduleID sql.NullString
		if err = rows.Scan(&item.SnapshotID, &item.ResticID, &item.MarkerID, &item.SourceID,
			&item.CommittedAt, &item.Verification, &pinned, &runID, &scheduleID, &partial); err != nil {
			return nil, nil, 0, err
		}
		item.PartialDeletion = partial != 0
		if !runID.Valid || !scheduleID.Valid {
			excluded = append(excluded, RetentionPreviewItem{
				SnapshotID: item.SnapshotID, CommittedAt: item.CommittedAt, Verification: item.Verification,
				Pinned: pinned != 0, Action: "exclude",
				Reason: "Принадлежность заданию не подтверждена (старый или восстановленный снимок) — снимок сохранён",
			})
			continue
		}
		if scheduleID.String != jobID {
			excludedOtherJobs++
			excluded = append(excluded, RetentionPreviewItem{
				SnapshotID: item.SnapshotID, CommittedAt: item.CommittedAt, Verification: item.Verification,
				Pinned: pinned != 0, Action: "exclude", Reason: "Снимок другого задания — снимок сохранён",
			})
			continue
		}
		at, parseErr := time.Parse(time.RFC3339Nano, item.CommittedAt)
		if parseErr != nil || at.IsZero() {
			return nil, nil, 0, fmt.Errorf("snapshot %s has invalid committed time", item.SnapshotID)
		}
		item.At = at
		item.Pinned = pinned != 0
		item.Verified = item.Verification == "data_sha256_verified" &&
			validResticID(item.ResticID) && validResticID(item.MarkerID)
		candidates = append(candidates, item)
	}
	return candidates, excluded, excludedOtherJobs, rows.Err()
}

func (s *Service) buildRetentionPlan(ctx context.Context, q retentionQueryer, jobID, sourceID, repositoryID string, policy JobRetention, now time.Time) (retentionPlan, error) {
	plan := retentionPlan{Preview: RetentionPreview{
		Policy: policy, Keep: []RetentionPreviewItem{}, Delete: []RetentionPreviewItem{},
		Excluded: []RetentionPreviewItem{},
	}}
	candidates, excluded, excludedOtherJobs, err := s.retentionCandidates(ctx, q, jobID, sourceID, repositoryID)
	if err != nil {
		return plan, err
	}
	plan.Preview.Excluded = excluded
	plan.Preview.ExcludedOtherJobs = excludedOtherJobs
	usable := make([]retentionCandidate, 0, len(candidates))
	partial := make([]retentionCandidate, 0)
	for _, item := range candidates {
		if item.PartialDeletion && item.Pinned {
			plan.Preview.Excluded = append(plan.Preview.Excluded, RetentionPreviewItem{
				SnapshotID: item.SnapshotID, CommittedAt: item.CommittedAt, Verification: item.Verification,
				Pinned: true, Action: "exclude",
				Reason: "Частично удалённый снимок закреплён — автоматическое удаление запрещено, требуется проверка",
			})
		} else if item.PartialDeletion {
			partial = append(partial, item)
		} else {
			usable = append(usable, item)
		}
	}
	points := make([]domain.Point, 0, len(usable))
	for _, item := range usable {
		held := item.Pinned || !validResticID(item.ResticID) || !validResticID(item.MarkerID)
		points = append(points, domain.Point{ID: item.SnapshotID, At: item.At, Verified: item.Verified, Held: held})
	}
	result, err := domain.PlanRetention(points, retentionDomainPolicy(policy), now)
	if err != nil {
		return plan, err
	}
	keepSet := map[string]bool{}
	for _, id := range result.Keep {
		keepSet[id] = true
	}
	for _, item := range usable {
		action := "delete"
		if keepSet[item.SnapshotID] {
			action = "keep"
		}
		previewItem := RetentionPreviewItem{
			SnapshotID: item.SnapshotID, CommittedAt: item.CommittedAt, Verification: item.Verification,
			Pinned: item.Pinned, Action: action,
		}
		if action == "delete" {
			previewItem.Reason = "Удаляется по политике хранения"
			plan.Preview.Delete = append(plan.Preview.Delete, previewItem)
			plan.Delete = append(plan.Delete, item)
			continue
		}
		reasons := retentionRuleReasons(result.Rules[item.SnapshotID], item, policy)
		if len(reasons) == 0 {
			reasons = []string{"Снимок защищён правилами безопасного удаления"}
		}
		previewItem.Reasons = reasons
		previewItem.Reason = strings.Join(reasons, "; ")
		plan.Preview.Keep = append(plan.Preview.Keep, previewItem)
	}
	for _, item := range partial {
		plan.Preview.Delete = append(plan.Preview.Delete, RetentionPreviewItem{
			SnapshotID: item.SnapshotID, CommittedAt: item.CommittedAt, Verification: item.Verification,
			Pinned: item.Pinned, Action: "delete",
			Reason: "Завершение ранее начатого удаления частично удалённого снимка",
		})
		plan.Delete = append(plan.Delete, item)
	}
	return plan, nil
}

var retentionMonthNames = [...]string{
	"январь", "февраль", "март", "апрель", "май", "июнь",
	"июль", "август", "сентябрь", "октябрь", "ноябрь", "декабрь",
}

func retentionRuleReasons(rules []domain.RetentionRule, item retentionCandidate, policy JobRetention) []string {
	reasons := make([]string, 0, len(rules))
	appendUnique := func(text string) {
		for _, existing := range reasons {
			if existing == text {
				return
			}
		}
		reasons = append(reasons, text)
	}
	for _, rule := range rules {
		switch rule.Kind {
		case domain.RuleRetainAll:
			appendUnique("Режим без удаления: снимок сохраняется")
		case domain.RuleHeld:
			if item.Pinned {
				appendUnique("Снимок закреплён")
			}
			if !validResticID(item.ResticID) || !validResticID(item.MarkerID) {
				appendUnique("Некорректный манифест: автоматическое удаление запрещено")
			}
		case domain.RuleMinAge:
			appendUnique(fmt.Sprintf("Снимок моложе минимального возраста (%d дн.)", policy.MinAgeDays))
		case domain.RuleCurrent:
			appendUnique("Актуальная последняя успешно проверенная копия")
		case domain.RuleNewest:
			appendUnique("Последний снимок задания")
		case domain.RuleKeepLast:
			appendUnique(fmt.Sprintf("Дополнительный последний снимок (%d из %d)", rule.Ordinal, policy.KeepLast))
		case domain.RuleDaily:
			appendUnique("Ежедневный снимок за " + formatRetentionDate(rule.Period))
		case domain.RuleWeekly:
			appendUnique(formatRetentionWeekReason(rule.Period))
		case domain.RuleMonthly:
			appendUnique("Ежемесячный снимок за " + formatRetentionMonth(rule.Period))
		case domain.RuleYearly:
			appendUnique("Ежегодный снимок за " + rule.Period)
		}
	}
	return reasons
}

func formatRetentionDate(period string) string {
	parsed, err := time.Parse("2006-01-02", period)
	if err != nil {
		return period
	}
	return parsed.Format("02.01.2006")
}

func formatRetentionWeekReason(period string) string {
	start, err := time.Parse("2006-01-02", period)
	if err != nil {
		return "Еженедельный снимок за " + period
	}
	end := start.AddDate(0, 0, 6)
	isoYear, isoWeek := start.ISOWeek()
	return fmt.Sprintf("Еженедельный снимок: неделя %04d-W%02d (%s–%s)", isoYear, isoWeek, start.Format("02.01.2006"), end.Format("02.01.2006"))
}

func formatRetentionMonth(period string) string {
	parsed, err := time.Parse("2006-01", period)
	if err != nil {
		return period
	}
	return fmt.Sprintf("%s %d", retentionMonthNames[parsed.Month()-1], parsed.Year())
}

func (s *Service) PreviewJobRetention(ctx context.Context, jobID string, requested *JobRetention) (RetentionPreview, error) {
	sourceID, repositoryID, timezone, err := s.jobRetentionTarget(ctx, s.catalog.DB, jobID)
	if err != nil {
		return RetentionPreview{}, err
	}
	policy, _, err := loadStoredJobRetention(ctx, s.catalog.DB, jobID, timezone)
	if err != nil {
		return RetentionPreview{}, err
	}
	if requested != nil {
		policy, err = normalizeRetentionPolicy(*requested, timezone)
		if err != nil {
			return RetentionPreview{}, err
		}
	}
	plan, err := s.buildRetentionPlan(ctx, s.catalog.DB, jobID, sourceID, repositoryID, policy, time.Now().UTC())
	if err != nil {
		return RetentionPreview{}, err
	}
	return plan.Preview, nil
}

func (s *Service) SetJobRetention(ctx context.Context, jobID string, input JobRetention) (JobRetentionStatus, error) {
	_, _, timezone, err := s.jobRetentionTarget(ctx, s.catalog.DB, jobID)
	if err != nil {
		return JobRetentionStatus{}, err
	}
	policy, err := normalizeRetentionPolicy(input, timezone)
	if err != nil {
		return JobRetentionStatus{}, err
	}
	tx, err := s.catalog.DB.BeginTx(ctx, nil)
	if err != nil {
		return JobRetentionStatus{}, err
	}
	defer tx.Rollback()
	var retentionRunning bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM retention_runs WHERE job_id=? AND state='running')`, jobID).Scan(&retentionRunning); err != nil {
		return JobRetentionStatus{}, err
	}
	if retentionRunning {
		return JobRetentionStatus{}, ErrRetentionRunning
	}
	oldPolicy, oldNext, err := loadStoredJobRetention(ctx, tx, jobID, timezone)
	if err != nil {
		return JobRetentionStatus{}, err
	}
	now := time.Now().UTC()
	var next *time.Time
	if policy.Enabled && policy.ScheduleIntervalHours > 0 {
		if oldNext != nil && !oldNext.Before(now) && oldPolicy.Enabled &&
			oldPolicy.ScheduleIntervalHours == policy.ScheduleIntervalHours {
			next = oldNext
		} else {
			value := now.Add(time.Duration(policy.ScheduleIntervalHours) * time.Hour).Truncate(time.Millisecond)
			next = &value
		}
	}
	var nextArg any
	if next != nil {
		nextArg = next.UnixMilli()
	}
	updated := now.Format(time.RFC3339Nano)
	if _, err = tx.ExecContext(ctx, `INSERT INTO job_retention_policies(job_id,enabled,keep_last,daily_days,weekly_weeks,monthly_months,yearly_years,min_age_days,timezone,schedule_interval_hours,next_run,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(job_id) DO UPDATE SET enabled=excluded.enabled,keep_last=excluded.keep_last,daily_days=excluded.daily_days,
		 weekly_weeks=excluded.weekly_weeks,monthly_months=excluded.monthly_months,yearly_years=excluded.yearly_years,
		 min_age_days=excluded.min_age_days,timezone=excluded.timezone,schedule_interval_hours=excluded.schedule_interval_hours,
		 next_run=excluded.next_run,updated_at=excluded.updated_at`,
		jobID, retentionBoolInt(policy.Enabled), policy.KeepLast, policy.DailyDays, policy.WeeklyWeeks, policy.MonthlyMonths,
		policy.YearlyYears, policy.MinAgeDays, policy.Timezone, policy.ScheduleIntervalHours, nextArg, updated); err != nil {
		return JobRetentionStatus{}, err
	}
	// Queued runs keep their durable plan and original IDs. The worker will
	// resolve them under repositoryWork against the actual Restic state:
	// already-started deletions are finished, untouched snapshots are kept
	// when the policy/job no longer matches the run.
	// Re-check that the job still exists in the same transaction.
	var exists int
	if err = tx.QueryRowContext(ctx, "SELECT 1 FROM schedule_entries WHERE id=? AND kind='backup'", jobID).Scan(&exists); err != nil {
		return JobRetentionStatus{}, err
	}
	if err = tx.Commit(); err != nil {
		return JobRetentionStatus{}, err
	}
	s.notifyRetention()
	status, err := s.JobRetentionStatus(ctx, jobID)
	if err == nil {
		status.NextRun = next
	}
	return status, err
}

func (s *Service) queueRetentionRun(ctx context.Context, q retentionQueryer, jobID, sourceID, repositoryID, trigger string, policy JobRetention, now time.Time) (RetentionRun, error) {
	plan, err := s.buildRetentionPlan(ctx, q, jobID, sourceID, repositoryID, policy, now)
	if err != nil {
		return RetentionRun{}, err
	}
	id, err := randomID()
	if err != nil {
		return RetentionRun{}, err
	}
	encoded, err := json.Marshal(policy)
	if err != nil {
		return RetentionRun{}, err
	}
	var jobName, sourceName, repositoryName string
	if err = q.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(e.display_name,''),src.display_name,''),
		COALESCE(src.display_name,''),COALESCE(NULLIF(st.display_name,''),?)
		FROM schedule_entries e
		LEFT JOIN sources src ON src.id=?
		LEFT JOIN storage_repositories st ON st.id=?
		WHERE e.id=?`, repositoryID, sourceID, repositoryID, jobID).Scan(&jobName, &sourceName, &repositoryName); err != nil {
		return RetentionRun{}, err
	}
	if _, err = q.ExecContext(ctx, `INSERT INTO retention_runs(id,job_id,repository_id,source_id,trigger,state,policy_json,created_at,planned_delete,
		job_name,source_name,repository_name)
		VALUES(?,?,?,?,?,'queued',?,?,?,?,?,?)`,
		id, jobID, repositoryID, sourceID, trigger, string(encoded), now.UnixMilli(), len(plan.Delete),
		jobName, sourceName, repositoryName); err != nil {
		return RetentionRun{}, err
	}
	for _, item := range plan.Delete {
		if _, err = q.ExecContext(ctx, `INSERT INTO retention_items(run_id,snapshot_id,restic_id,marker_id,source_id,committed_at,state,updated_at)
			VALUES(?,?,?,?,?,?,'planned',?)`, id, item.SnapshotID, item.ResticID, item.MarkerID, item.SourceID, item.CommittedAt, now.UnixMilli()); err != nil {
			return RetentionRun{}, err
		}
	}
	return s.loadRetentionRun(ctx, q, id)
}

func (s *Service) QueueJobRetention(ctx context.Context, jobID string) (RetentionRun, error) {
	if !safeID(jobID) {
		return RetentionRun{}, errors.New("invalid job ID")
	}
	tx, err := s.catalog.DB.BeginTx(ctx, nil)
	if err != nil {
		return RetentionRun{}, err
	}
	defer tx.Rollback()
	sourceID, repositoryID, timezone, err := s.jobRetentionTarget(ctx, tx, jobID)
	if err != nil {
		return RetentionRun{}, err
	}
	policy, _, err := loadStoredJobRetention(ctx, tx, jobID, timezone)
	if err != nil {
		return RetentionRun{}, err
	}
	if !policy.Enabled {
		plan, planErr := s.buildRetentionPlan(ctx, tx, jobID, sourceID, repositoryID, policy, time.Now().UTC())
		if planErr != nil {
			return RetentionRun{}, planErr
		}
		if len(plan.Delete) == 0 {
			return RetentionRun{}, ErrRetentionDisabled
		}
	}
	var active bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM retention_runs WHERE job_id=? AND state IN ('queued','running'))`, jobID).Scan(&active); err != nil {
		return RetentionRun{}, err
	}
	if active {
		return RetentionRun{}, ErrRetentionBusy
	}
	run, err := s.queueRetentionRun(ctx, tx, jobID, sourceID, repositoryID, "manual", policy, time.Now().UTC())
	if err != nil {
		return RetentionRun{}, err
	}
	if err = tx.Commit(); err != nil {
		return RetentionRun{}, err
	}
	s.notifyRetention()
	return run, nil
}

func (s *Service) retentionRuns(ctx context.Context, jobID string) ([]RetentionRun, error) {
	rows, err := s.catalog.DB.QueryContext(ctx, `SELECT id FROM retention_runs WHERE job_id=? ORDER BY created_at DESC,id DESC LIMIT ?`, jobID, retentionHistoryLimit)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	runs := make([]RetentionRun, 0, len(ids))
	for _, id := range ids {
		run, err := s.loadRetentionRun(ctx, s.catalog.DB, id)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, nil
}

func (s *Service) loadRetentionRun(ctx context.Context, q retentionQueryer, id string) (RetentionRun, error) {
	var run RetentionRun
	var encoded string
	var created int64
	var started, finished, nextAttempt, pruneNext sql.NullInt64
	var pruneBlobs sql.NullInt64
	var pruneSize sql.NullString
	err := q.QueryRowContext(ctx, `SELECT r.id,r.job_id,r.repository_id,r.source_id,r.trigger,r.state,r.policy_json,r.created_at,
		r.started_at,r.finished_at,r.planned_delete,r.deleted_count,r.detail,r.attempts,r.next_attempt_at,r.notes,
		COALESCE(r.prune_run_id,''),COALESCE(p.state,''),COALESCE(p.origin,''),p.reported_blobs,p.reported_size,COALESCE(p.attempts,0),p.next_attempt_at
		FROM retention_runs r LEFT JOIN prune_runs p ON p.id=r.prune_run_id WHERE r.id=?`, id).Scan(&run.ID, &run.JobID, &run.RepositoryID, &run.SourceID, &run.Trigger, &run.State, &encoded,
		&created, &started, &finished, &run.PlannedDelete, &run.DeletedCount, &run.Detail, &run.Attempts, &nextAttempt, &run.Notes,
		&run.PruneRunID, &run.PruneState, &run.PruneOrigin, &pruneBlobs, &pruneSize, &run.PruneAttempts, &pruneNext)
	if err != nil {
		return run, err
	}
	run.CreatedAt = time.UnixMilli(created).UTC()
	run.StartedAt = unixMillisPointer(started)
	run.FinishedAt = unixMillisPointer(finished)
	run.NextAttemptAt = unixMillisPointer(nextAttempt)
	run.PruneNextAttemptAt = unixMillisPointer(pruneNext)
	if pruneBlobs.Valid {
		value := pruneBlobs.Int64
		run.PruneReportedBlobs = &value
	}
	if pruneSize.Valid {
		value := pruneSize.String
		run.PruneReportedSize = &value
	}
	if err = json.Unmarshal([]byte(encoded), &run.Policy); err != nil {
		return run, err
	}
	rows, err := q.QueryContext(ctx, `SELECT snapshot_id,committed_at,state,detail,restic_id,marker_id,source_id FROM retention_items WHERE run_id=? ORDER BY committed_at DESC,snapshot_id DESC`, id)
	if err != nil {
		return run, err
	}
	defer rows.Close()
	run.Items = []RetentionItem{}
	for rows.Next() {
		var item RetentionItem
		if err = rows.Scan(&item.SnapshotID, &item.CommittedAt, &item.State, &item.Detail, &item.ResticID, &item.MarkerID, &item.SourceID); err != nil {
			return run, err
		}
		if item.State == "skipped" {
			run.SkippedCount++
		}
		if item.State == "failed" {
			run.FailedCount++
		}
		run.Items = append(run.Items, item)
	}
	if err = rows.Err(); err != nil {
		return run, err
	}
	run.NotDeleted = max(0, run.PlannedDelete-run.DeletedCount)
	return run, nil
}

func retentionBoolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func unixMillisPointer(value sql.NullInt64) *time.Time {
	if !value.Valid {
		return nil
	}
	t := time.UnixMilli(value.Int64).UTC()
	return &t
}

func (s *Service) JobRetentionStatus(ctx context.Context, jobID string) (JobRetentionStatus, error) {
	var status JobRetentionStatus
	sourceID, repositoryID, timezone, err := s.jobRetentionTarget(ctx, s.catalog.DB, jobID)
	if err != nil {
		return status, err
	}
	status.JobID = jobID
	status.Policy, status.NextRun, err = loadStoredJobRetention(ctx, s.catalog.DB, jobID, timezone)
	if err != nil {
		return status, err
	}
	plan, err := s.buildRetentionPlan(ctx, s.catalog.DB, jobID, sourceID, repositoryID, status.Policy, time.Now().UTC())
	if err != nil {
		return status, err
	}
	status.Preview = plan.Preview
	status.Runs, err = s.retentionRuns(ctx, jobID)
	if err != nil {
		return status, err
	}
	status.SpaceWarning, err = s.storageSpaceWarning(ctx, repositoryID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return status, err
	}
	for _, run := range status.Runs {
		if run.State == "failed" || run.State == "interrupted" {
			status.LastError = run.Detail
			break
		}
	}
	return status, nil
}

func (s *Service) SetSnapshotPinned(ctx context.Context, id string, pinned bool) (Snapshot, error) {
	if !safeID(id) {
		return Snapshot{}, errors.New("invalid snapshot ID")
	}
	var repositoryID string
	err := s.catalog.DB.QueryRowContext(ctx, `SELECT repository_id FROM snapshots WHERE id=? AND state='committed'`, id).Scan(&repositoryID)
	if err != nil {
		return Snapshot{}, err
	}
	// Pin shares the same per-repository admission lock as backups, checks and
	// retention. A deletion in progress yields a clear conflict instead of a
	// false success; a successful pin before deletion makes executeRetention
	// skip the snapshot under this same lock.
	release, ok := s.tryRepositoryWork(repositoryID)
	if !ok {
		return Snapshot{}, ErrSnapshotBusy
	}
	defer release()
	var resticID, markerID string
	err = s.catalog.DB.QueryRowContext(ctx, `SELECT f.restic_id,sp.manifest_ref
		FROM file_snapshots f JOIN snapshots sp ON sp.id=f.snapshot_id
		WHERE f.snapshot_id=? AND sp.repository_id=? AND sp.state='committed'`, id, repositoryID).
		Scan(&resticID, &markerID)
	if err != nil {
		return Snapshot{}, err
	}
	if pinned {
		reason, err := s.snapshotPartialDeletionReason(ctx, repositoryID, id, resticID, markerID)
		if err != nil {
			return Snapshot{}, err
		}
		if reason != "" {
			return Snapshot{}, fmt.Errorf("%w: %s", ErrSnapshotPartial, reason)
		}
	}
	result, err := s.catalog.DB.ExecContext(ctx, `UPDATE file_snapshots SET pinned=?
		WHERE snapshot_id=? AND EXISTS(SELECT 1 FROM snapshots WHERE id=? AND repository_id=? AND state='committed')`,
		retentionBoolInt(pinned), id, id, repositoryID)
	if err != nil {
		return Snapshot{}, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return Snapshot{}, err
	}
	if n == 0 {
		return Snapshot{}, sql.ErrNoRows
	}
	return s.Snapshot(ctx, id)
}

func (s *Service) StoragePruneRuns(ctx context.Context, repositoryID string) ([]PruneRun, error) {
	if !safeID(repositoryID) {
		return nil, errors.New("invalid repository ID")
	}
	return s.pruneRuns(ctx, `repository_id=?`, 20, repositoryID)
}

func (s *Service) pruneRuns(ctx context.Context, where string, limit int, args ...any) ([]PruneRun, error) {
	rows, err := s.catalog.DB.QueryContext(ctx, `SELECT id,repository_id,trigger,origin,COALESCE(retention_run_id,''),state,
		created_at,started_at,finished_at,next_attempt_at,attempts,retry_pending,reported_blobs,reported_size,detail,notes
		FROM prune_runs WHERE `+where+` ORDER BY created_at DESC,id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PruneRun{}
	for rows.Next() {
		var run PruneRun
		var created int64
		var started, finished, nextAttempt, reportedBlobs sql.NullInt64
		var reportedSize sql.NullString
		var retry int
		if err = rows.Scan(&run.ID, &run.RepositoryID, &run.Trigger, &run.Origin, &run.RetentionRunID, &run.State,
			&created, &started, &finished, &nextAttempt, &run.Attempts, &retry, &reportedBlobs, &reportedSize, &run.Detail, &run.Notes); err != nil {
			return nil, err
		}
		run.CreatedAt = time.UnixMilli(created).UTC()
		run.StartedAt = unixMillisPointer(started)
		run.FinishedAt = unixMillisPointer(finished)
		run.NextAttemptAt = unixMillisPointer(nextAttempt)
		run.RetryPending = retry != 0
		if reportedBlobs.Valid {
			value := reportedBlobs.Int64
			run.ReportedBlobs = &value
		}
		if reportedSize.Valid {
			value := reportedSize.String
			run.ReportedSize = &value
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

func (s *Service) QueueStoragePrune(ctx context.Context, repositoryID string) (PruneRun, error) {
	if !safeID(repositoryID) {
		return PruneRun{}, errors.New("invalid repository ID")
	}
	id, err := randomID()
	if err != nil {
		return PruneRun{}, err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	row, err := s.catalog.DB.ExecContext(ctx, `INSERT INTO prune_runs(id,repository_id,trigger,origin,state,created_at,repository_name)
		SELECT ?,st.id,'manual','manual','queued',?,COALESCE(NULLIF(st.display_name,''),st.id)
		FROM storage_repositories st WHERE st.id=?
		ON CONFLICT DO NOTHING`, id, now.UnixMilli(), repositoryID)
	if err != nil {
		return PruneRun{}, err
	}
	n, err := row.RowsAffected()
	if err != nil {
		return PruneRun{}, err
	}
	if n == 0 {
		var exists bool
		if err = s.catalog.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM storage_repositories WHERE id=?)`, repositoryID).Scan(&exists); err != nil {
			return PruneRun{}, err
		}
		if !exists {
			return PruneRun{}, sql.ErrNoRows
		}
		// A manual request can accelerate a durable pending automatic cleanup
		// instead of being rejected by the single-open-prune constraint.
		var pendingID string
		err = s.catalog.DB.QueryRowContext(ctx, `SELECT id FROM prune_runs
			WHERE repository_id=? AND state='failed' AND retry_pending=1
			ORDER BY created_at DESC,id DESC LIMIT 1`, repositoryID).Scan(&pendingID)
		if err == nil {
			updated, updateErr := s.catalog.DB.ExecContext(ctx, `UPDATE prune_runs SET state='queued',retry_pending=0,
				next_attempt_at=NULL,finished_at=NULL,trigger='manual',
				detail='Ожидает выполнения после ручного запроса.' WHERE id=? AND state='failed' AND retry_pending=1`, pendingID)
			if updateErr == nil {
				if changed, _ := updated.RowsAffected(); changed == 1 {
					s.notifyRetention()
					runs, loadErr := s.pruneRuns(ctx, `id=?`, 1, pendingID)
					if loadErr != nil {
						return PruneRun{}, loadErr
					}
					if len(runs) != 1 {
						return PruneRun{}, sql.ErrNoRows
					}
					return runs[0], nil
				}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return PruneRun{}, err
		}
		return PruneRun{}, ErrPruneBusy
	}
	s.notifyRetention()
	return PruneRun{ID: id, RepositoryID: repositoryID, Trigger: "manual", Origin: "manual", State: "queued", CreatedAt: now}, nil
}

func storageSpaceWarning(free, total uint64) string {
	if total == 0 {
		return ""
	}
	var warnings []string
	if free < total/10 {
		percent := float64(free) / float64(total) * 100
		warnings = append(warnings, fmt.Sprintf("свободно %.1f%% места", math.Round(percent*10)/10))
	}
	if free < 1<<30 {
		warnings = append(warnings, "свободно менее 1 ГиБ")
	}
	if len(warnings) == 0 {
		return ""
	}
	return "Внимание: " + strings.Join(warnings, ", ") + ". Проверьте политику хранения и выполните ротацию; после удаления снимков BackupHub автоматически поставит prune, либо запустите отдельный prune при необходимости."
}

func (s *Service) storageSpaceWarning(ctx context.Context, repositoryID string) (string, error) {
	var path, mountPath string
	if err := s.catalog.DB.QueryRowContext(ctx, `SELECT path,mount_path FROM storage_repositories WHERE id=?`, repositoryID).Scan(&path, &mountPath); err != nil {
		return "", err
	}
	if mountPath != "" && !storagehelper.MountPresent(mountPath) {
		return "Хранилище недоступно: том не смонтирован.", nil
	}
	if path == "" {
		path = s.repo.path
	}
	var stats syscall.Statfs_t
	if err := syscall.Statfs(path, &stats); err != nil {
		return "Хранилище недоступно: невозможно определить свободное место.", nil
	}
	free := stats.Bavail * uint64(stats.Bsize)
	total := stats.Blocks * uint64(stats.Bsize)
	return storageSpaceWarning(free, total), nil
}

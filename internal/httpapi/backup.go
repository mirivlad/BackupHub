package httpapi

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/mirivlad/BackupHub/internal/backup"
	"github.com/mirivlad/BackupHub/internal/scheduler"
)

// backupAPI keeps all source/restore information behind session authentication.
// Credentials are accepted only on Create; no GET response returns them.
func (s *Server) backupAPI(w http.ResponseWriter, r *http.Request) {
	if s.backup == nil {
		jsonResponse(w, 503, map[string]string{"error": "backup engine unavailable"})
		return
	}
	user, _, csrf, ok := s.current(w, r)
	if !ok {
		return
	}
	isAdmin := user.Role == "administrator"
	canBackup := isAdmin || user.Role == "backup_operator"
	canRestore := isAdmin || user.Role == "restore_operator"
	isRead := canBackup || canRestore || user.Role == "viewer" || user.Role == "auditor"
	if !isRead {
		jsonResponse(w, 403, map[string]string{"error": "permission denied"})
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if !csrfValid(r, csrf) {
			jsonResponse(w, 403, map[string]string{"error": "invalid CSRF token"})
			return
		}
	}
	suffix := strings.TrimPrefix(r.URL.Path, "/api/v1/backup/")
	path := strings.Split(strings.Trim(suffix, "/"), "/")
	fail := func(err error) {
		if errors.Is(err, sql.ErrNoRows) {
			jsonResponse(w, 404, map[string]string{"error": "resource not found"})
			return
		}
		if errors.Is(err, backup.ErrSourceCheckBusy) {
			jsonResponse(w, 409, map[string]string{"error": "Уже выполняется проверка или изменение источника. Повторите позже."})
			return
		}
		if errors.Is(err, backup.ErrVerificationBusy) || errors.Is(err, backup.ErrRetentionBusy) || errors.Is(err, backup.ErrPruneBusy) ||
			errors.Is(err, backup.ErrSnapshotBusy) || errors.Is(err, backup.ErrSnapshotPartial) || errors.Is(err, backup.ErrRetentionRunning) {
			jsonResponse(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, backup.ErrRetentionDisabled) || errors.Is(err, backup.ErrRetentionInvalid) {
			jsonResponse(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, backup.ErrRestoreCheckUnsupported) || errors.Is(err, backup.ErrRestoreCheckPath) {
			jsonResponse(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, backup.ErrRestoreNameTooLong) {
			jsonResponse(w, http.StatusBadRequest, map[string]string{"error": backup.ErrRestoreNameTooLong.Error()})
			return
		}
		if backup.IsRepositoryLocked(err) {
			jsonResponse(w, http.StatusConflict, map[string]string{"error": "Репозиторий занят другим процессом Restic. Повторите операцию позже."})
			return
		}
		if errors.Is(err, backup.ErrJobAlreadyRunning) {
			jsonResponse(w, http.StatusConflict, map[string]string{"error": "Задание уже выполняется или ожидает запуска. Повторный запуск невозможен до завершения."})
			return
		}
		if errors.Is(err, scheduler.ErrNoPendingRetry) {
			jsonResponse(w, http.StatusConflict, map[string]string{"error": "У операции больше нет доступного ожидающего повтора."})
			return
		}
		if errors.Is(err, backup.ErrJobPaused) {
			jsonResponse(w, http.StatusConflict, map[string]string{"error": "Задание приостановлено. Сначала включите его."})
			return
		}
		jsonResponse(w, 400, map[string]string{"error": publicError(err)})
	}
	if len(path) == 1 {
		switch path[0] {
		case "status":
			if !method(w, r, http.MethodGet) {
				return
			}
			jsonResponse(w, 200, map[string]any{"engine": "restic", "connected": true, "supported_sources": []string{"local", "smb", "sftp", "postgres", "postgres_1c"}, "production_ready": false})
			return
		case "workload":
			if !method(w, r, http.MethodGet) {
				return
			}
			timezone := r.URL.Query().Get("timezone")
			if timezone == "" {
				timezone = "UTC"
			}
			overview, err := s.backup.Workload(r.Context(), timezone)
			if err != nil {
				fail(err)
				return
			}
			jsonResponse(w, 200, overview)
			return
		case "storages":
			switch r.Method {
			case http.MethodGet:
				storages, err := s.backup.ListStorages(r.Context())
				if err != nil {
					fail(err)
					return
				}
				jsonResponse(w, 200, map[string]any{"storages": storages})
			case http.MethodPost:
				if !isAdmin {
					jsonResponse(w, 403, map[string]string{"error": "administrator required"})
					return
				}
				var payload backup.CreateStorage
				if !decode(w, r, &payload) {
					return
				}
				storage, err := s.backup.ProvisionStorage(r.Context(), payload)
				if err != nil {
					slog.Warn("storage provisioning failed", "error", err)
					fail(err)
					return
				}
				s.backup.Audit(r.Context(), user.ID, "storage.created", storage.ID)
				jsonResponse(w, 201, storage)
			default:
				method(w, r, http.MethodGet)
			}
			return
		case "jobs":
			switch r.Method {
			case http.MethodGet:
				items, err := s.backup.ListJobs(r.Context())
				if err != nil {
					fail(err)
					return
				}
				jsonResponse(w, 200, map[string]any{"jobs": items})
			case http.MethodPost:
				if !isAdmin {
					jsonResponse(w, 403, map[string]string{"error": "admin required"})
					return
				}
				var input backup.CreateBackupJob
				if !decode(w, r, &input) {
					return
				}
				item, err := s.backup.CreateJob(r.Context(), input)
				if err != nil {
					fail(err)
					return
				}
				s.backup.Audit(r.Context(), user.ID, "job.created", item.ID)
				jsonResponse(w, 201, item)
			default:
				method(w, r, http.MethodGet)
			}
			return
		case "sources":
			switch r.Method {
			case http.MethodGet:
				sources, err := s.backup.ListSources(r.Context())
				if err != nil {
					fail(err)
					return
				}
				jsonResponse(w, 200, map[string]any{"sources": sources})
			case http.MethodPost:
				if !isAdmin {
					jsonResponse(w, 403, map[string]string{"error": "admin required"})
					return
				}
				var input backup.CreateSource
				if !decodeSource(w, r, &input) {
					return
				}
				output, err := s.backup.Create(r.Context(), input)
				if err != nil {
					fail(err)
					return
				}
				s.backup.Audit(r.Context(), user.ID, "source.created", output.ID)
				jsonResponse(w, 201, output)
			default:
				method(w, r, http.MethodGet)
			}
			return
		case "runs":
			if !method(w, r, http.MethodGet) {
				return
			}
			var runs []scheduler.Run
			var err error
			if sourceID := r.URL.Query().Get("source_id"); sourceID != "" {
				runs, err = s.backup.SourceRuns(r.Context(), sourceID)
			} else {
				runs, err = s.backup.RecentRuns(r.Context())
			}
			if err != nil {
				fail(err)
				return
			}
			jsonResponse(w, 200, map[string]any{"runs": runs})
			return
		case "journal":
			if !method(w, r, http.MethodGet) {
				return
			}
			q := r.URL.Query()
			filter := backup.ExecutionJournalFilter{
				Type: q.Get("type"), State: q.Get("state"), From: q.Get("from"), To: q.Get("to"),
				JobID: q.Get("job_id"), SourceID: q.Get("source_id"), RepositoryID: q.Get("repository_id"),
				Sort: q.Get("sort"), Order: q.Get("order"), Limit: 50,
			}
			var err error
			if q.Has("limit") {
				filter.Limit, err = strconv.Atoi(q.Get("limit"))
				if err != nil || filter.Limit < 1 || filter.Limit > 100 {
					jsonResponse(w, 400, map[string]string{"error": "Некорректные параметры журнала выполнения"})
					return
				}
			}
			if q.Has("offset") {
				filter.Offset, err = strconv.Atoi(q.Get("offset"))
				if err != nil || filter.Offset < 0 {
					jsonResponse(w, 400, map[string]string{"error": "Некорректные параметры журнала выполнения"})
					return
				}
			}
			page, err := s.backup.ExecutionJournal(r.Context(), filter)
			if err != nil {
				fail(err)
				return
			}
			jsonResponse(w, http.StatusOK, page)
			return
		case "snapshot-summary":
			if !method(w, r, http.MethodGet) {
				return
			}
			summary, err := s.backup.SourceSnapshotSummaries(r.Context())
			if err != nil {
				fail(err)
				return
			}
			jsonResponse(w, 200, map[string]any{"sources": summary})
			return
		case "snapshots":
			if !method(w, r, http.MethodGet) {
				return
			}
			q := r.URL.Query()
			limit, offset := 500, 0
			var err error
			if q.Has("limit") {
				limit, err = strconv.Atoi(q.Get("limit"))
				if err != nil || limit < 1 || limit > 500 {
					jsonResponse(w, 400, map[string]string{"error": "invalid limit"})
					return
				}
			}
			if q.Has("offset") {
				offset, err = strconv.Atoi(q.Get("offset"))
				if err != nil || offset < 0 {
					jsonResponse(w, 400, map[string]string{"error": "invalid offset"})
					return
				}
			}
			page, err := s.backup.SnapshotPage(r.Context(), backup.SnapshotFilter{SourceID: q.Get("source_id"), RepositoryID: q.Get("repository_id"), Verification: q.Get("verification"), From: q.Get("from"), To: q.Get("to"), Limit: limit, Offset: offset, GroupBySource: q.Get("group") == "source", OldestFirst: q.Get("order") == "asc"})
			if err != nil {
				fail(err)
				return
			}
			jsonResponse(w, 200, page)
			return
		}
	}
	if len(path) == 2 && path[0] == "jobs" && path[1] == "preview" {
		if !method(w, r, http.MethodPost) {
			return
		}
		var req backup.ScheduleProfile
		if !decode(w, r, &req) {
			return
		}
		next, err := backup.PreviewSchedule(req, 5)
		if err != nil {
			fail(err)
			return
		}
		jsonResponse(w, 200, map[string]any{"next_runs": next})
		return
	}
	if len(path) >= 3 && path[0] == "jobs" && path[2] == "retention" {
		id := path[1]
		if len(path) == 3 {
			switch r.Method {
			case http.MethodGet:
				status, err := s.backup.JobRetentionStatus(r.Context(), id)
				if err != nil {
					fail(err)
					return
				}
				jsonResponse(w, http.StatusOK, status)
			case http.MethodPut:
				if !isAdmin {
					jsonResponse(w, http.StatusForbidden, map[string]string{"error": "administrator required"})
					return
				}
				var input backup.JobRetention
				if !decode(w, r, &input) {
					return
				}
				status, err := s.backup.SetJobRetention(r.Context(), id, input)
				if err != nil {
					fail(err)
					return
				}
				s.backup.Audit(r.Context(), user.ID, "job.retention_updated", id)
				jsonResponse(w, http.StatusOK, status)
			default:
				w.Header().Set("Allow", "GET, PUT")
				jsonResponse(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			}
			return
		}
		if len(path) == 4 {
			switch path[3] {
			case "preview":
				if !isAdmin || !method(w, r, http.MethodPost) {
					if !isAdmin {
						jsonResponse(w, http.StatusForbidden, map[string]string{"error": "administrator required"})
					}
					return
				}
				var input backup.JobRetention
				if !decode(w, r, &input) {
					return
				}
				preview, err := s.backup.PreviewJobRetention(r.Context(), id, &input)
				if err != nil {
					fail(err)
					return
				}
				jsonResponse(w, http.StatusOK, preview)
				return
			case "run":
				if !isAdmin || !method(w, r, http.MethodPost) {
					if !isAdmin {
						jsonResponse(w, http.StatusForbidden, map[string]string{"error": "administrator required"})
					}
					return
				}
				run, err := s.backup.QueueJobRetention(r.Context(), id)
				if err != nil {
					fail(err)
					return
				}
				s.backup.Audit(r.Context(), user.ID, "job.retention_queued", id)
				jsonResponse(w, http.StatusAccepted, run)
				return
			}
		}
		jsonResponse(w, http.StatusNotFound, map[string]string{"error": "unknown retention operation"})
		return
	}
	if len(path) == 3 && path[0] == "sources" && path[2] == "check" {
		if !method(w, r, http.MethodPost) {
			return
		}
		if !isAdmin {
			jsonResponse(w, 403, map[string]string{"error": "administrator required"})
			return
		}
		result, err := s.backup.CheckSource(r.Context(), path[1])
		if errors.Is(err, backup.ErrSourceCheckBusy) {
			jsonResponse(w, 409, map[string]string{"error": "Уже выполняется проверка источника. Повторите позже."})
			return
		}
		if err != nil {
			fail(err)
			return
		}
		s.backup.AuditWithStatus(r.Context(), user.ID, "source.access_checked", path[1], result.Status)
		jsonResponse(w, 200, result)
		return
	}
	if len(path) == 2 && (path[0] == "jobs" || path[0] == "sources") {
		if !isAdmin || !method(w, r, http.MethodPut) {
			return
		}
		if path[0] == "sources" {
			var input backup.CreateSource
			if !decodeSource(w, r, &input) {
				return
			}
			result, err := s.backup.UpdateSource(r.Context(), path[1], input)
			if err != nil {
				fail(err)
				return
			}
			s.backup.Audit(r.Context(), user.ID, "source.updated", path[1])
			jsonResponse(w, 200, result)
		} else {
			var input backup.CreateBackupJob
			if !decode(w, r, &input) {
				return
			}
			result, err := s.backup.UpdateJob(r.Context(), path[1], input)
			if err != nil {
				fail(err)
				return
			}
			s.backup.Audit(r.Context(), user.ID, "job.updated", path[1])
			jsonResponse(w, 200, result)
		}
		return
	}
	if len(path) == 3 && path[0] == "jobs" {
		id, action := path[1], path[2]
		if !canBackup || r.Method != http.MethodPost {
			jsonResponse(w, 403, map[string]string{"error": "backup permission and POST required"})
			return
		}
		switch action {
		case "storage":
			if !isAdmin {
				jsonResponse(w, 403, map[string]string{"error": "admin required"})
				return
			}
			var req struct {
				RepositoryID string `json:"repository_id"`
			}
			if !decode(w, r, &req) {
				return
			}
			if err := s.backup.SelectJobStorage(r.Context(), id, req.RepositoryID); err != nil {
				fail(err)
				return
			}
			s.backup.Audit(r.Context(), user.ID, "job.storage_changed", id)
			jsonResponse(w, 200, map[string]string{"repository_id": req.RepositoryID})
		case "run":
			if err := s.backup.Manual(r.Context(), id); err != nil {
				fail(err)
				return
			}
			s.backup.Audit(r.Context(), user.ID, "backup.queued", id)
			jsonResponse(w, 202, map[string]any{"queued": true, "job_id": id})
		case "retry", "cancel-retry":
			var input struct {
				OperationID string `json:"operation_id"`
			}
			if !decode(w, r, &input) {
				return
			}
			if err := s.backup.ChangeRetry(r.Context(), id, input.OperationID, action == "cancel-retry"); err != nil {
				fail(err)
				return
			}
			s.backup.Audit(r.Context(), user.ID, "backup."+action, input.OperationID)
			jsonResponse(w, 200, map[string]string{"operation_id": input.OperationID})
		case "pause", "resume":
			if !isAdmin {
				jsonResponse(w, 403, map[string]string{"error": "admin required"})
				return
			}
			if err := s.backup.Pause(r.Context(), id, action == "resume"); err != nil {
				fail(err)
				return
			}
			s.backup.Audit(r.Context(), user.ID, "job."+action, id)
			jsonResponse(w, 200, map[string]any{"job_id": id, "enabled": action == "resume"})
		default:
			jsonResponse(w, 404, map[string]string{"error": "unknown job operation"})
		}
		return
	}
	if len(path) == 3 && path[0] == "storages" {
		id, operation := path[1], path[2]
		switch operation {
		case "checks":
			switch r.Method {
			case http.MethodGet:
				checks, err := s.backup.StorageChecks(r.Context(), id)
				if err != nil {
					fail(err)
					return
				}
				jsonResponse(w, http.StatusOK, checks)
			case http.MethodPost:
				if !canBackup {
					jsonResponse(w, http.StatusForbidden, map[string]string{"error": "backup permission required"})
					return
				}
				var input struct {
					Mode string `json:"mode"`
				}
				if !decode(w, r, &input) {
					return
				}
				run, err := s.backup.QueueRepositoryCheck(r.Context(), id, input.Mode)
				if err != nil {
					fail(err)
					return
				}
				s.backup.Audit(r.Context(), user.ID, "storage.check_queued", run.ID)
				jsonResponse(w, http.StatusAccepted, run)
			default:
				w.Header().Set("Allow", "GET, POST")
				jsonResponse(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			}
			return
		case "check-schedule":
			if !method(w, r, http.MethodPut) {
				return
			}
			if !isAdmin {
				jsonResponse(w, http.StatusForbidden, map[string]string{"error": "administrator required"})
				return
			}
			var input struct {
				Mode          string `json:"mode"`
				IntervalHours *int   `json:"interval_hours"`
			}
			if !decode(w, r, &input) {
				return
			}
			if input.IntervalHours == nil {
				jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "укажите период проверки"})
				return
			}
			schedule, err := s.backup.SetCheckSchedule(r.Context(), id, input.Mode, *input.IntervalHours)
			if err != nil {
				fail(err)
				return
			}
			s.backup.Audit(r.Context(), user.ID, "storage.check_schedule_updated", id)
			jsonResponse(w, http.StatusOK, schedule)
			return
		case "prune":
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST")
				jsonResponse(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
				return
			}
			if !isAdmin {
				jsonResponse(w, http.StatusForbidden, map[string]string{"error": "administrator required"})
				return
			}
			run, err := s.backup.QueueStoragePrune(r.Context(), id)
			if err != nil {
				fail(err)
				return
			}
			s.backup.Audit(r.Context(), user.ID, "storage.prune_queued", id)
			jsonResponse(w, http.StatusAccepted, run)
			return
		}
	}
	if len(path) == 2 && path[0] == "storages" {
		if !isAdmin {
			jsonResponse(w, 403, map[string]string{"error": "administrator required"})
			return
		}
		if !method(w, r, http.MethodGet) {
			return
		}
		switch path[1] {
		case "mounts":
			mounts, err := s.backup.StorageMounts(r.Context())
			if err != nil {
				fail(err)
				return
			}
			jsonResponse(w, 200, map[string]any{"mounts": mounts})
		case "browse":
			entries, err := s.backup.BrowseStorage(r.Context(), r.URL.Query().Get("path"))
			if err != nil {
				fail(err)
				return
			}
			jsonResponse(w, 200, map[string]any{"entries": entries})
		default:
			jsonResponse(w, 404, map[string]string{"error": "unknown storage operation"})
		}
		return
	}
	if len(path) == 2 && path[0] == "snapshots" {
		if !method(w, r, http.MethodGet) {
			return
		}
		snapshot, err := s.backup.Snapshot(r.Context(), path[1])
		if err != nil {
			fail(err)
			return
		}
		jsonResponse(w, 200, snapshot)
		return
	}
	if len(path) == 3 && path[0] == "snapshots" {
		id, operation := path[1], path[2]
		switch operation {
		case "restore-checks":
			switch r.Method {
			case http.MethodGet:
				runs, err := s.backup.RestoreChecks(r.Context(), id)
				if err != nil {
					fail(err)
					return
				}
				jsonResponse(w, http.StatusOK, map[string]any{"runs": runs})
			case http.MethodPost:
				if !canRestore {
					jsonResponse(w, http.StatusForbidden, map[string]string{"error": "restore permission required"})
					return
				}
				var input struct {
					Path string `json:"path"`
				}
				// v0.6.0 clients send an empty body for automatic sampling.
				if r.ContentLength != 0 && !decode(w, r, &input) {
					return
				}
				run, err := s.backup.QueueRestoreCheck(r.Context(), id, input.Path)
				if err != nil {
					fail(err)
					return
				}
				s.backup.Audit(r.Context(), user.ID, "snapshot.restore_check_queued", run.ID)
				jsonResponse(w, http.StatusAccepted, run)
			default:
				w.Header().Set("Allow", "GET, POST")
				jsonResponse(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			}
			return
		case "files":
			if !method(w, r, http.MethodGet) {
				return
			}
			// Request one shallow directory or a bounded recursive search result.
			query := r.URL.Query()
			offset := 0
			limit := 120
			if value := query.Get("offset"); value != "" {
				parsed, parseErr := strconv.Atoi(value)
				if parseErr != nil {
					jsonResponse(w, 400, map[string]string{"error": "Некорректный номер страницы"})
					return
				}
				offset = parsed
			}
			if value := query.Get("limit"); value != "" {
				parsed, parseErr := strconv.Atoi(value)
				if parseErr != nil {
					jsonResponse(w, 400, map[string]string{"error": "Некорректный размер страницы"})
					return
				}
				limit = parsed
			}
			var page backup.BrowsePage
			var err error
			if query.Get("folders") == "1" {
				page, err = s.backup.BrowseFolders(r.Context(), id, query.Get("dir"), offset, limit)
			} else {
				page, err = s.backup.BrowseSnapshot(r.Context(), id, query.Get("dir"), query.Get("q"), offset, limit)
			}
			if err != nil {
				fail(err)
				return
			}
			jsonResponse(w, 200, page)
			return
		case "download":
			if !canRestore {
				jsonResponse(w, 403, map[string]string{"error": "restore permission required"})
				return
			}
			if !method(w, r, http.MethodGet) {
				return
			}
			selections := r.URL.Query()["path"]
			if len(selections) > 64 {
				jsonResponse(w, 400, map[string]string{"error": "too many paths"})
				return
			}
			single := r.URL.Query().Get("mode") == "single"
			s.backup.Audit(r.Context(), user.ID, "snapshot.export_requested", id)
			if err := s.backup.Download(r.Context(), id, selections, single, w); err != nil {
				// Streaming may have started. Don't write a second HTTP response to an
				// already-written ZIP or raw-file response.
				slog.Warn("snapshot download aborted", "snapshot_id", id, "error", publicError(err))
			}
			return
		case "restore":
			if !canRestore {
				jsonResponse(w, 403, map[string]string{"error": "restore permission required"})
				return
			}
			if !method(w, r, http.MethodPost) {
				return
			}
			var req struct {
				Paths []string `json:"paths"`
			}
			if !decode(w, r, &req) {
				return
			}
			destination, err := s.backup.RestoreToNewDirectory(r.Context(), id, req.Paths)
			if err != nil {
				fail(err)
				return
			}
			s.backup.Audit(r.Context(), user.ID, "snapshot.restore_to_new", id)
			jsonResponse(w, 201, map[string]any{"directory": destination, "in_place": false})
			return
		case "pin":
			if !canBackup {
				jsonResponse(w, 403, map[string]string{"error": "backup permission required"})
				return
			}
			if !method(w, r, http.MethodPut) {
				return
			}
			var req struct {
				Pinned bool `json:"pinned"`
			}
			if !decode(w, r, &req) {
				return
			}
			snapshot, err := s.backup.SetSnapshotPinned(r.Context(), id, req.Pinned)
			if err != nil {
				fail(err)
				return
			}
			s.backup.Audit(r.Context(), user.ID, "snapshot.pin_changed", id)
			jsonResponse(w, http.StatusOK, snapshot)
			return
		}
	}
	jsonResponse(w, 404, map[string]string{"error": "unknown backup endpoint"})
}
func publicError(err error) string {
	if err == nil {
		return ""
	}
	// Never copy raw errors from child command diagnostics into HTTP responses:
	// they may contain usernames, source paths or protocol details.
	if errors.Is(err, sql.ErrNoRows) {
		return "resource not found"
	}
	if errors.Is(err, backup.ErrBrowseInvalidRequest) {
		return "Некорректный путь, поиск или номер страницы"
	}
	if errors.Is(err, backup.ErrBrowseDirectoryNotFound) {
		return "Папка не найдена в выбранном снимке"
	}
	if strings.HasPrefix(err.Error(), "invalid journal") {
		return "Некорректные параметры журнала выполнения"
	}
	if errors.Is(err, backup.ErrPasswordlessResticUnsupported) {
		return "Для хранения без пароля нужен Restic версии 0.17.0 или новее"
	}
	msg := err.Error()
	for _, safe := range []string{"неизвестный режим проверки хранилища", "выберите режим проверки и период", "invalid cron rule", "unknown schedule timezone", "invalid schedule timezone", "invalid first run", "first run date and time required", "invalid interval", "invalid scheduling mode", "invalid weekdays", "choose weekdays", "choose minutes", "source not found", "cannot edit", "invalid source name", "invalid SMB domain or username", "invalid password clearing request", "unsupported source type", "local source overlaps", "local source must be", "source overlaps", "SMB host", "SFTP host", "SFTP password", "PostgreSQL host", "invalid source or storage", "invalid job name", "retry count must", "retry interval must", "destination storage unavailable"} {
		if strings.HasPrefix(msg, safe) {
			if strings.HasPrefix(msg, "invalid cron rule") {
				return "Некорректное правило расписания: проверьте выбор минут, часов и дней"
			}
			return msg
		}
	}
	return "operation rejected or failed; consult server journal for details"
}

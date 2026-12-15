package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/mirivlad/BackupHub/internal/scheduler"
	"time"
)

func (s *Service) ListSources(ctx context.Context) ([]Source, error) {
	rows, err := s.catalog.DB.QueryContext(ctx, `SELECT s.id,s.display_name,s.kind,s.settings_json,COALESCE(t.fingerprint,''),COALESCE(c.status,''),COALESCE(c.hint,''),COALESCE(c.checked_at,'') FROM sources s LEFT JOIN ssh_trusted_hosts t ON t.source_id=s.id LEFT JOIN source_access_checks c ON c.source_id=s.id ORDER BY s.display_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Source{}
	for rows.Next() {
		var out Source
		var encoded string
		if err = rows.Scan(&out.ID, &out.Name, &out.Kind, &encoded, &out.HostKeyFingerprint, &out.AccessStatus, &out.AccessHint, &out.AccessCheckedAt); err != nil {
			return nil, err
		}
		var settings Settings
		if err = json.Unmarshal([]byte(encoded), &settings); err != nil {
			return nil, err
		}
		out.Host = settings.Host
		out.Path = settings.Path
		out.Share = settings.Share
		out.Username = settings.Username
		out.Database = settings.Database
		out.AuthMethod = settings.AuthMethod
		out.CaptureMode = settings.CaptureMode
		out.FullIntervalDays = settings.FullIntervalDays
		out.SMBDialect = settings.SMBDialect
		out.LastSMBDialect = settings.LastSMBDialect
		if out.Kind == "smb" && out.SMBDialect == "" {
			out.SMBDialect = "auto"
		}
		if (out.Kind == "smb" || out.Kind == "sftp") && out.CaptureMode == "" {
			out.CaptureMode = captureStaging
		}
		if out.Kind == "local" && out.AccessCheckedAt == "" {
			out.AccessStatus, out.AccessHint = assessLocalAccess(out.Path)
		}
		exposeSMBLogin(&out)
		result = append(result, out)
	}
	return result, rows.Err()
}
func (s *Service) source(ctx context.Context, id string) (Source, Settings, string, error) {
	var out Source
	var settings Settings
	var encoded string
	var secret sql.NullString
	err := s.catalog.DB.QueryRowContext(ctx, `SELECT id,display_name,kind,settings_json,secret_ref FROM sources WHERE id=?`, id).Scan(&out.ID, &out.Name, &out.Kind, &encoded, &secret)
	if err != nil {
		return out, settings, "", err
	}
	if err = json.Unmarshal([]byte(encoded), &settings); err != nil {
		return out, settings, "", err
	}
	return out, settings, secret.String, nil
}

var ErrJobAlreadyRunning = errors.New("backup job is already running or queued")
var ErrJobPaused = errors.New("backup job is paused")

// Manual queues an independent execution without modifying next_run_unix.
func (s *Service) Manual(ctx context.Context, id string) error {
	if !safeID(id) {
		return errors.New("invalid job ID")
	}
	result, err := s.catalog.DB.ExecContext(ctx, `UPDATE schedule_entries SET manual_pending=1,manual_queued_unix=?
   WHERE id=? AND enabled=1 AND active_run_id IS NULL AND manual_pending=0 AND NOT EXISTS (
    SELECT 1 FROM backup_operations WHERE schedule_id=schedule_entries.id AND state IN ('running','waiting'))`, time.Now().Unix(), id)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		var enabled, manual int
		var active sql.NullString
		err = s.catalog.DB.QueryRowContext(ctx, `SELECT enabled,manual_pending,active_run_id FROM schedule_entries WHERE id=?`, id).Scan(&enabled, &manual, &active)
		if err != nil {
			return err
		}
		if enabled == 0 {
			return ErrJobPaused
		}
		return ErrJobAlreadyRunning
	}
	s.notify()
	return nil
}
func (s *Service) Pause(ctx context.Context, id string, enabled bool) error {
	active := 0
	if enabled {
		active = 1
	}
	result, err := s.catalog.DB.ExecContext(ctx,
		`UPDATE schedule_entries SET enabled=?,manual_pending=CASE WHEN ?=0 THEN 0 ELSE manual_pending END,
		manual_queued_unix=CASE WHEN ?=0 THEN NULL ELSE manual_queued_unix END WHERE id=?`,
		active, active, active, id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	s.notify()
	return nil
}
func (s *Service) RecentRuns(ctx context.Context) ([]scheduler.Run, error) {
	return s.scheduler.RecentRuns(ctx, 100)
}

func (s *Service) SourceRuns(ctx context.Context, sourceID string) ([]scheduler.Run, error) {
	if !safeID(sourceID) {
		return nil, errors.New("invalid source ID")
	}
	return s.scheduler.RecentSourceRuns(ctx, sourceID, 100)
}

func (s *Service) ChangeRetry(ctx context.Context, id, operationID string, cancel bool) error {
	if !safeID(id) || !safeID(operationID) {
		return errors.New("invalid job or operation ID")
	}
	if err := s.scheduler.ChangeRetry(ctx, id, operationID, cancel); err != nil {
		return err
	}
	s.notify()
	return nil
}

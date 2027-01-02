package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/mirivlad/BackupHub/internal/domain"
	"github.com/mirivlad/BackupHub/internal/scheduler"
	"github.com/mirivlad/BackupHub/internal/storagehelper"
)

func (s *Service) Execute(parent context.Context, t scheduler.Task, report func(domain.JobState) error) (result error) {
	sink := newProgressSink(s.catalog.DB, t.RunID)
	stats := newProgressTracker(sink.submit)
	parent = context.WithValue(parent, attemptProgressKey{}, stats)
	defer func() {
		result = stats.failure(result)
		stats.finish(result, parent.Err() != nil)
		sink.waitFinal(progressFinalWait)
	}()
	stopHeartbeat := stats.startHeartbeat(progressHeartbeatEvery)
	defer stopHeartbeat()
	ctx, stop := s.watchOperation(parent)
	defer stop()
	ctx, resticNotes := withResticNotes(ctx)
	defer func() { s.updateRunNotes(t.RunID, resticNotes.String()) }()
	reportPhase := report
	report = func(state domain.JobState) error {
		noteProgress(ctx)
		return reportPhase(state)
	}
	started := t.StartedAt
	if started.IsZero() {
		started = time.Now()
	}
	source, settings, ref, err := s.source(ctx, t.DatasetID)
	if err != nil {
		return err
	}
	transport := "staging"
	if source.Kind == "local" {
		transport = "local"
	} else if mountedMode(settings.CaptureMode) {
		transport = "direct"
	}
	noteProgressSource(ctx, source.Kind, transport)
	if t.Kind != "backup" {
		return errors.New("unsupported executor kind")
	}
	repoID := t.RepositoryID
	if repoID == "" {
		return errors.New("missing destination storage")
	}
	destination, err := s.repositoryFor(ctx, repoID)
	if err != nil {
		return storageFailure(ctx, err)
	}
	pending, err := s.loadPublication(ctx, t)
	if err != nil {
		return err
	}
	if pending.runID != "" {
		noteResumePublication(ctx)
		return s.resumePublication(ctx, t, destination, pending, report)
	}
	if source.Kind == "local" {
		status, _ := assessLocalAccess(settings.Path)
		switch status {
		case "ok":
			if settings.LocalMount == "" {
				settings.LocalMount, err = localSourceMount(settings.Path)
				if err != nil {
					return sourceFailure(ctx, err)
				}
				encoded, encodeErr := json.Marshal(settings)
				if encodeErr != nil {
					return encodeErr
				}
				if _, err = s.catalog.DB.ExecContext(ctx, `UPDATE sources SET settings_json=? WHERE id=?`, string(encoded), source.ID); err != nil {
					return backupFailure(ctx, "snapshot_catalog_failed", err)
				}
			}
			if err = checkLocalMount(ctx, settings); err != nil {
				return err
			}
			noteReadSkipped(ctx, "local")
		case "missing":
			return fmt.Errorf("%w: local directory not found or hidden: %s", scheduler.ErrSourceUnavailable, settings.Path)
		case "denied":
			return fmt.Errorf("%w: backuphub cannot read local directory: %s", scheduler.ErrSourcePermissionDenied, settings.Path)
		case "error":
			return fmt.Errorf("%w: local directory could not be opened: %s", scheduler.ErrSourceUnavailable, settings.Path)
		default:
			return sourceFailure(ctx, errors.New("local source is not a readable directory"))
		}
	}
	if err = report(domain.JobPreparing); err != nil {
		return err
	}
	var password string
	if ref != "" {
		data, err := s.vault.Get(ctx, ref)
		if err != nil {
			return backupFailure(ctx, "source_configuration", err)
		}
		password = string(data)
		for i := range data {
			data[i] = 0
		}
	}
	if err = report(domain.JobCapturing); err != nil {
		return err
	}
	staging := s.stageDir
	if repoID != PrimaryStorageID {
		// Stage remote trees on the SELECTED backup volume, not on the OS disk.
		staging = filepath.Join(filepath.Dir(destination.path), "staging")
	}
	useMount := mountedMode(settings.CaptureMode) && (source.Kind == "smb" || source.Kind == "sftp")
	if source.Kind != "local" && !useMount {
		if err = s.cleanInterruptedStaging(ctx, staging); err != nil {
			return backupFailure(ctx, "snapshot_catalog_failed", err)
		}
	}
	var root string
	var cleanup func()
	nameEncoding := nameEncodingNone
	read := mountedRead{}
	checkMount := func() error { return nil }
	if useMount {
		lease, e := s.mountRemote(ctx, source, settings, password, ref)
		if e != nil {
			return sourceFailure(ctx, e)
		}
		root, cleanup = lease.Path(), lease.Close
		noteAttemptDialect(ctx, lease.SMBDialect())
		checkMount = func() error {
			if e := lease.Check(); e != nil {
				return fmt.Errorf("%w: %v", scheduler.ErrSourceUnavailable, e)
			}
			return nil
		}
		defer cleanup()
		read, err = s.mountedReadOptions(ctx, source.ID, repoID, root, source.Kind, settings, time.Now())
		if err != nil {
			return backupFailure(ctx, "snapshot_catalog_failed", err)
		}
		if err = checkMount(); err != nil {
			return err
		}
		noteReadSkipped(ctx, "direct")
	} else {
		root, cleanup, nameEncoding, err = s.capture(ctx, t.RunID, source.ID, source.Kind, settings, password, staging)
	}
	password = ""
	if err != nil {
		var failure *scheduler.BackupFailure
		if errors.As(err, &failure) {
			return err
		}
		return sourceFailure(ctx, err)
	}
	notePhaseDone(ctx, "read", "")
	if !useMount {
		defer cleanup()
	}
	if err = report(domain.JobCommitting); err != nil {
		return err
	}
	noteProgressNameEncoding(ctx, nameEncoding)
	notePhaseStart(ctx, "restic", "Запись в Restic")
	native, err := destination.treeBackupWithRead(ctx, root, source.ID, read)
	if err != nil {
		if useMount && ctx.Err() == nil {
			if mountErr := checkMount(); mountErr != nil {
				return mountErr
			}
		}
		code := "restic_backup_failed"
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 3 {
			code = "restic_partial_backup"
		}
		if source.Kind == "local" && ctx.Err() == nil {
			if mountErr := checkLocalMount(ctx, settings); mountErr != nil {
				return mountErr
			}
			if status, _ := assessLocalAccess(settings.Path); status == "missing" {
				return fmt.Errorf("%w: local source disappeared during backup", scheduler.ErrSourceUnavailable)
			}
		}
		return s.resticFailure(ctx, t.RepositoryID, code, err)
	}
	if source.Kind == "local" {
		if err = checkLocalMount(ctx, settings); err != nil {
			return err
		}
	}
	if err = checkMount(); err != nil {
		return err
	}
	// Read back the new snapshot before publishing it in the catalog.
	if err = report(domain.JobVerifying); err != nil {
		return err
	}
	notePhaseDone(ctx, "restic", "")
	notePhaseStart(ctx, "verify", "Проверка данных снимка")
	if err = destination.verifySnapshotEncoding(ctx, native, root, nameEncoding); err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "restic snapshot verification failed", "run_id", t.RunID,
				"job_id", t.ID, "repository_id", repoID, "detail", scheduler.AttemptFailureDetail("restic_verification_failed", err))
		}
		return s.resticFailure(ctx, t.RepositoryID, "restic_verification_failed", err)
	}
	if err = checkMount(); err != nil {
		return err
	}
	notePhaseDone(ctx, "verify", "")
	captured := time.Now()
	at := captured.UTC().Format(time.RFC3339Nano)
	duration := max(int64(0), captured.Sub(started).Milliseconds())
	consistency := "best_effort"
	if useMount && !read.force {
		consistency = metadataIncremental
	}
	fidelity := "basic_metadata"
	if source.Kind == "postgres" {
		consistency = "application_consistent"
		fidelity = "logical_dump"
	}
	if source.Kind == postgres1CKind {
		consistency = "application_consistent"
		fidelity = "logical_dump_split_config"
	}
	if source.Kind == "smb" || source.Kind == smb1Kind {
		fidelity = "content_and_timestamps"
	}
	marker := portableRecord{Format: portableTreeFormat, ID: t.OperationID, AttemptID: t.RunID, SourceID: source.ID, SourceName: source.Name, Kind: source.Kind, Root: root, ResticID: native, NameEncoding: nameEncoding, At: at, DataVerified: true, Consistency: consistency, Fidelity: fidelity, CaptureDurationMS: &duration}
	notePhaseStart(ctx, "publish", "Сохранение манифеста")
	if err = s.savePublication(ctx, t, marker); err != nil {
		return err
	}
	if err = s.publish(ctx, t, destination, marker, report, false); err != nil {
		return err
	}
	notePhaseDone(ctx, "publish", "Снимок опубликован")
	return nil
}

func localSourceMount(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	return storagehelper.ContainingMount(resolved)
}

func checkLocalMount(ctx context.Context, settings Settings) error {
	mount, err := localSourceMount(settings.Path)
	if err != nil {
		return sourceFailure(ctx, err)
	}
	if mount != settings.LocalMount {
		return fmt.Errorf("%w: source mount changed", scheduler.ErrSourceUnavailable)
	}
	return nil
}

func insertCommittedTree(ctx context.Context, tx *sql.Tx, repoID, markerID, runID string, rec portableRecord) error {
	if !validNameEncoding(rec.NameEncoding) {
		return errors.New("invalid snapshot name encoding")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO snapshots(id,dataset_id,repository_id,state,manifest_ref,created_at) VALUES(?,?,?,?,?,?)`,
		rec.ID, rec.SourceID, repoID, "committed", markerID, rec.At); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO file_snapshots(snapshot_id,source_id,restic_id,root_path,committed_at,verification,fidelity,consistency,run_id,capture_duration_ms,name_encoding)
	 VALUES(?,?,?,?,?,?,?,?,NULLIF(?,''),?,?)`,
		rec.ID, rec.SourceID, rec.ResticID, rec.Root, rec.At, "data_sha256_verified", rec.Fidelity, rec.Consistency, runID, rec.CaptureDurationMS, rec.NameEncoding)
	return err
}
func (s *Service) capture(ctx context.Context, runID, sourceID, kind string, settings Settings, password, staging string) (string, func(), string, error) {
	if kind == "local" {
		return filepath.Clean(settings.Path), func() {}, nameEncodingNone, nil
	}
	root, cleanup, err := s.newStaging(ctx, staging, runID)
	if err != nil {
		failure := storageFailure(ctx, err)
		if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
			failure.Code = "storage_full"
		}
		return "", nil, nameEncodingNone, failure
	}
	nameEncoding := nameEncodingNone
	switch kind {
	case "smb", smb1Kind:
		var used bool
		used, err = captureSMBEncoding(ctx, settings, password, root)
		if used {
			nameEncoding = nameEncodingLongV1
		}
	case "sftp":
		var used bool
		used, err = s.captureSFTPEncoding(ctx, sourceID, settings, password, root)
		if used {
			nameEncoding = nameEncodingLongV1
		}
	case "postgres":
		err = capturePostgres(ctx, settings, password, root)
	case postgres1CKind:
		err = capturePostgres1C(ctx, settings, password, root)
	default:
		err = errors.New("unsupported capture kind")
	}
	if err != nil {
		cleanup()
		return "", func() {}, nameEncodingNone, err
	}
	return root, cleanup, nameEncoding, nil
}

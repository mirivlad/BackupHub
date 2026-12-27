package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/mirivlad/BackupHub/internal/audit"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const snapshotQuery = `SELECT f.snapshot_id,f.source_id,s.display_name,s.kind,f.restic_id,f.root_path,f.committed_at,f.verification,
 f.fidelity,f.consistency,sp.repository_id,f.capture_duration_ms,r.started_at,r.finished_at,COALESCE(vc.state,''),vc.finished_at,f.pinned,
 EXISTS(SELECT 1 FROM retention_items ri WHERE ri.snapshot_id=f.snapshot_id AND ri.state IN ('marker_removed','restic_removed'))
 FROM file_snapshots f JOIN sources s ON f.source_id=s.id JOIN snapshots sp ON sp.id=f.snapshot_id
 LEFT JOIN schedule_runs r ON r.id=f.run_id
 LEFT JOIN verification_runs vc ON vc.id=(
   SELECT v.id FROM verification_runs v WHERE v.snapshot_id=f.snapshot_id
   ORDER BY v.queued_at DESC,v.id DESC LIMIT 1
 )`

type SnapshotFilter struct {
	SourceID, RepositoryID, Verification, From, To string
	Limit, Offset                                  int
	GroupBySource, OldestFirst                     bool
}
type SnapshotPage struct {
	Snapshots []Snapshot `json:"snapshots"`
	Total     int        `json:"total"`
}
type SourceSnapshotSummary struct {
	SourceID string   `json:"source_id"`
	Count    int      `json:"count"`
	Latest   Snapshot `json:"latest"`
}

func (s *Service) ListSnapshots(ctx context.Context, sourceID string) ([]Snapshot, error) {
	page, err := s.SnapshotPage(ctx, SnapshotFilter{SourceID: sourceID, Limit: 500})
	return page.Snapshots, err
}
func (s *Service) SnapshotPage(ctx context.Context, filter SnapshotFilter) (SnapshotPage, error) {
	page := SnapshotPage{Snapshots: []Snapshot{}}
	if filter.Limit < 1 || filter.Limit > 500 || filter.Offset < 0 {
		return page, errors.New("invalid snapshot pagination")
	}
	where := " WHERE sp.state='committed'"
	args := []any{}
	for _, item := range []struct{ field, value string }{{"f.source_id", filter.SourceID}, {"sp.repository_id", filter.RepositoryID}} {
		if item.value != "" {
			if !safeID(item.value) {
				return page, errors.New("invalid source or repository ID")
			}
			where += " AND " + item.field + "=?"
			args = append(args, item.value)
		}
	}
	if filter.Verification != "" {
		switch filter.Verification {
		case "verified":
			where += " AND f.verification='data_sha256_verified'"
		case "unverified":
			where += " AND f.verification<>'data_sha256_verified'"
		default:
			return page, errors.New("invalid verification filter")
		}
	}
	for _, item := range []struct{ op, value string }{{">=", filter.From}, {"<", filter.To}} {
		if item.value != "" {
			t, err := time.Parse(time.RFC3339Nano, item.value)
			if err != nil {
				return page, errors.New("invalid date filter")
			}
			where += " AND julianday(f.committed_at)" + item.op + "julianday(?)"
			args = append(args, t.UTC().Format(time.RFC3339Nano))
		}
	}
	tx, err := s.catalog.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM file_snapshots f JOIN snapshots sp ON sp.id=f.snapshot_id JOIN sources s ON s.id=f.source_id"+where, args...).Scan(&page.Total); err != nil {
		return page, err
	}
	order := " DESC"
	if filter.OldestFirst {
		order = " ASC"
	}
	group := ""
	if filter.GroupBySource {
		group = "s.display_name COLLATE NOCASE ASC,f.source_id ASC,"
	}
	rows, err := tx.QueryContext(ctx, snapshotQuery+where+" ORDER BY "+group+"f.committed_at"+order+",f.snapshot_id"+order+" LIMIT ? OFFSET ?", append(args, filter.Limit, filter.Offset)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		v, err := scanSnapshot(rows)
		if err != nil {
			return page, err
		}
		page.Snapshots = append(page.Snapshots, v)
	}
	if err = rows.Err(); err != nil {
		return page, err
	}
	if err = rows.Close(); err != nil {
		return page, err
	}
	return page, tx.Commit()
}
func (s *Service) SourceSnapshotSummaries(ctx context.Context) ([]SourceSnapshotSummary, error) {
	// Count the entire committed catalog, independently of history pagination.
	tx, err := s.catalog.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT f.source_id,COUNT(*) FROM file_snapshots f JOIN snapshots sp ON sp.id=f.snapshot_id WHERE sp.state='committed' GROUP BY f.source_id`)
	if err != nil {
		return nil, err
	}
	out := []SourceSnapshotSummary{}
	for rows.Next() {
		var v SourceSnapshotSummary
		if err = rows.Scan(&v.SourceID, &v.Count); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, v)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Latest, err = scanSnapshot(tx.QueryRowContext(ctx, snapshotQuery+" WHERE sp.state='committed' AND f.source_id=? ORDER BY f.committed_at DESC,f.snapshot_id DESC LIMIT 1", out[i].SourceID))
		if err != nil {
			return nil, err
		}
	}
	return out, tx.Commit()
}
func (s *Service) Snapshot(ctx context.Context, id string) (Snapshot, error) {
	if !safeID(id) {
		return Snapshot{}, errors.New("invalid snapshot ID")
	}
	return scanSnapshot(s.catalog.DB.QueryRowContext(ctx, snapshotQuery+` WHERE f.snapshot_id=? AND sp.state='committed'`, id))
}

func scanSnapshot(row interface{ Scan(...any) error }) (Snapshot, error) {
	var s Snapshot
	var duration, checkFinished sql.NullInt64
	var checkState string
	var started, finished sql.NullString
	var partial int
	if err := row.Scan(&s.ID, &s.SourceID, &s.SourceName, &s.Kind, &s.ResticID, &s.Root, &s.At, &s.Verification,
		&s.Fidelity, &s.Consistency, &s.RepositoryID, &duration, &started, &finished, &checkState, &checkFinished, &s.Pinned, &partial); err != nil {
		return s, err
	}
	s.PartialDeletion = partial != 0
	start, startErr := time.Parse(time.RFC3339Nano, started.String)
	end, endErr := time.Parse(time.RFC3339Nano, finished.String)
	if startErr == nil && endErr == nil && !end.Before(start) {
		elapsed := end.Sub(start).Milliseconds()
		s.DurationMS = &elapsed
	} else if duration.Valid {
		s.DurationMS = &duration.Int64
	}
	s.RestoreCheck = checkStatus(checkState, checkFinished, defaultCheckFreshness, time.Now())
	s.CanTestRestore = supportsRestoreCheck(s.Kind) ||
		(s.Kind == recoveredSourceKind && (s.Consistency == "best_effort" || s.Consistency == metadataIncremental) &&
			(s.Fidelity == "basic_metadata" || s.Fidelity == "content_and_timestamps"))
	return s, nil
}
func (s *Service) Files(ctx context.Context, id string) ([]File, error) {
	snap, err := s.Snapshot(ctx, id)
	if err != nil {
		return nil, err
	}
	repo, err := s.repositoryFor(ctx, snap.RepositoryID)
	if err != nil {
		return nil, err
	}
	entries, err := repo.listTree(ctx, snap.ResticID)
	if err != nil {
		return nil, err
	}
	out := make([]File, 0, len(entries))
	for _, e := range entries {
		rel, err := relativeTo(snap.Root, e.Path)
		if err != nil || rel == "." {
			continue
		}
		// Do not present special nodes as selectable regular files.
		kind := e.Type
		if kind != "file" && kind != "dir" {
			kind = "other"
		}
		out = append(out, File{Path: rel, Name: filepath.Base(rel), Type: kind, Size: e.Size, Modified: e.MTime})
	}
	return out, nil
}
func (s *Service) Download(ctx context.Context, id string, selections []string, single bool, w http.ResponseWriter) error {
	snap, err := s.Snapshot(ctx, id)
	if err != nil {
		return err
	}
	repo, err := s.repositoryFor(ctx, snap.RepositoryID)
	if err != nil {
		return err
	}
	if single {
		if len(selections) != 1 {
			return errors.New("single download requires exactly one path")
		}
		return repo.downloadSingle(ctx, snap.ResticID, snap.Root, selections[0], w)
	}
	if len(selections) > 64 {
		return errors.New("too many selections")
	}
	// Ensure there is at least one matching file before streaming headers. All
	// archive members come from one immutable Restic snapshot.
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", snap.ID+".zip"))
	return repo.zipSelection(ctx, snap.ResticID, snap.Root, selections, w)
}
func (s *Service) Audit(ctx context.Context, actor, action, resource string) {
	s.AuditWithStatus(ctx, actor, action, resource, "")
}
func (s *Service) AuditWithStatus(ctx context.Context, actor, action, resource, status string) {
	tx, err := s.catalog.DB.BeginTx(ctx, nil)
	if err == nil {
		defer tx.Rollback()
		err = audit.Write(ctx, tx, actor, action, resource, status, "", "")
		if err == nil {
			err = tx.Commit()
		}
	}
	if err != nil {
		slog.Error("unable to persist audit event", "error", safeFailure(err))
	}
}
func (s *Service) ResticCheck(ctx context.Context, all bool) error { return s.repo.check(ctx, all) }
func (s *Service) KeyFingerprint() (string, error) {
	data, err := os.ReadFile(s.repo.passwordFile)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:8]), nil
}

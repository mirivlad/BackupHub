// Package audit records human-readable, non-secret audit metadata.
// Historical rows are never rewritten: current labels are explicitly marked
// as such when original metadata was not captured.
package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type Event struct {
	ID       int64    `json:"id"`
	At       string   `json:"at"`
	Actor    string   `json:"actor"`
	Action   string   `json:"action"`
	Resource string   `json:"resource"`
	Details  Metadata `json:"details"`
}
type Metadata struct {
	Version        int    `json:"version,omitempty"`
	ActorName      string `json:"actor_name,omitempty"`
	ActorRole      string `json:"actor_role,omitempty"`
	ObjectKind     string `json:"object_kind,omitempty"`
	ObjectName     string `json:"object_name,omitempty"`
	Result         string `json:"result"`
	StatusCode     string `json:"status_code,omitempty"`
	AttemptedLogin string `json:"attempted_login,omitempty"`
	PeerIP         string `json:"peer_ip,omitempty"`
}
type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func resultFor(action string) string {
	switch action {
	case "auth.login_failed":
		return "failed"
	case "source.access_checked":
		return "unknown" // older events did not record result
	case "backup.queued", "backup.retry", "storage.check_queued", "snapshot.restore_check_queued", "job.retention_queued", "storage.prune_queued":
		return "queued"
	case "snapshot.export_requested":
		return "requested"
	case "job.retention_failed", "storage.prune_failed", "storage.prune_interrupted":
		return "failed"
	case "admin.created", "auth.login", "auth.logout", "source.created", "source.updated", "job.created", "job.updated", "job.storage_changed", "job.pause", "job.resume", "backup.cancel-retry", "storage.created", "storage.check_schedule_updated", "snapshot.restore_to_new", "system.default_storage_mode_changed", "job.retention_updated", "job.retention_completed", "snapshot.pin_changed", "storage.prune_completed":
		return "success"
	default:
		return "unknown"
	}
}

func labels(ctx context.Context, q queryer, actor, action, resource string) (Metadata, error) {
	m := Metadata{Result: resultFor(action)}
	if actor != "" {
		err := q.QueryRowContext(ctx, "SELECT username,role FROM users WHERE id=?", actor).Scan(&m.ActorName, &m.ActorRole)
		if err != nil && err != sql.ErrNoRows {
			return m, err
		}
	}
	var query string
	id := resource
	switch {
	case strings.HasPrefix(action, "auth."):
		m.ObjectKind = "session"
	case action == "admin.created":
		m.ObjectKind = "user"
		id = strings.TrimPrefix(resource, "user:")
		query = "SELECT username FROM users WHERE id=?"
	case strings.HasPrefix(action, "source."):
		m.ObjectKind = "source"
		query = "SELECT display_name FROM sources WHERE id=?"
	case strings.HasPrefix(action, "job.") || action == "backup.queued":
		m.ObjectKind = "job"
		query = "SELECT COALESCE(NULLIF(e.display_name,''),s.display_name) FROM schedule_entries e JOIN datasets d ON d.id=e.dataset_id JOIN sources s ON s.id=d.source_id WHERE e.id=?"
	case action == "backup.retry" || action == "backup.cancel-retry":
		m.ObjectKind = "operation"
		query = "SELECT COALESCE(NULLIF(e.display_name,''),s.display_name) FROM backup_operations o JOIN schedule_entries e ON e.id=o.schedule_id JOIN datasets d ON d.id=e.dataset_id JOIN sources s ON s.id=d.source_id WHERE o.id=?"
	case action == "storage.check_queued":
		m.ObjectKind = "storage"
		query = "SELECT s.display_name FROM verification_runs v JOIN storage_repositories s ON s.id=v.repository_id WHERE v.id=?"
	case strings.HasPrefix(action, "storage."):
		m.ObjectKind = "storage"
		query = "SELECT display_name FROM storage_repositories WHERE id=?"
	case action == "snapshot.restore_check_queued":
		m.ObjectKind = "snapshot"
		query = "SELECT s.display_name || ' · ' || f.committed_at FROM verification_runs v JOIN file_snapshots f ON f.snapshot_id=v.snapshot_id JOIN sources s ON s.id=f.source_id WHERE v.id=?"
	case strings.HasPrefix(action, "snapshot."):
		m.ObjectKind = "snapshot"
		query = "SELECT s.display_name || ' · ' || f.committed_at FROM file_snapshots f JOIN sources s ON s.id=f.source_id WHERE f.snapshot_id=?"
	case action == "system.default_storage_mode_changed":
		m.ObjectKind = "settings"
		if resource == "password" || resource == "no_password" {
			m.StatusCode = resource
		}
	default:
		m.ObjectKind = "unknown"
	}
	if query != "" {
		err := q.QueryRowContext(ctx, query, id).Scan(&m.ObjectName)
		if err != nil && err != sql.ErrNoRows {
			return m, err
		}
	}
	return m, nil
}

// Write snapshots actor/object names and roles at event time. Extras are
// only typed status codes and validated attempted login/peer address.
func Write(ctx context.Context, q queryer, actor, action, resource, status, login, peer string) error {
	m, err := labels(ctx, q, actor, action, resource)
	if err != nil {
		return err
	}
	m.Version = 1
	if action == "source.access_checked" {
		switch status {
		case "ok":
			m.Result = "success"
			m.StatusCode = status
		case "denied", "missing", "auth_failed", "timeout", "network", "host_key", "unsupported", "invalid", "error":
			m.Result = "failed"
			m.StatusCode = status
		}
	}
	if action == "auth.login_failed" {
		m.AttemptedLogin = login
		m.PeerIP = peer
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, "INSERT INTO audit_events(occurred_at,actor,action,resource,metadata_json) VALUES(?,?,?,?,?)", time.Now().UTC().Format(time.RFC3339Nano), actor, action, resource, string(data))
	return err
}
func List(ctx context.Context, db *sql.DB, limit int, before int64) ([]Event, error) {
	if limit < 1 || limit > 100 || before < 0 {
		return nil, fmt.Errorf("invalid audit page")
	}
	rows, err := db.QueryContext(ctx, "SELECT id,occurred_at,actor,action,resource,metadata_json FROM audit_events WHERE (?=0 OR id<?) ORDER BY id DESC LIMIT ?", before, before, limit)
	if err != nil {
		return nil, err
	}
	events := make([]Event, 0)
	for rows.Next() {
		var event Event
		var raw string
		if err = rows.Scan(&event.ID, &event.At, &event.Actor, &event.Action, &event.Resource, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		// Do not expose arbitrary historical JSON.
		if err = json.Unmarshal([]byte(raw), &event.Details); err != nil {
			event.Details = Metadata{}
		}
		events = append(events, event)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	// Catalog uses one connection; resolve old rows only after closing cursor.
	for i := range events {
		e := &events[i]
		if e.Details.Version != 1 {
			e.Details, err = labels(ctx, db, e.Actor, e.Action, e.Resource)
			if err != nil {
				return nil, err
			}
		}
	}
	return events, nil
}

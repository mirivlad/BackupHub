package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	sqlite "modernc.org/sqlite"
)

const SchemaVersion = 20

// Catalog stores operational state; the portable repository manifest must
// remain sufficient for rebuilding the snapshot index after database loss.
type Catalog struct {
	DB         *sql.DB
	InstanceID string
	DataDir    string
}

func Open(dataDir string) (_ *Catalog, err error) {
	if dataDir == "" {
		return nil, errors.New("data directory required")
	}
	if err = os.MkdirAll(dataDir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dataDir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("data directory must be a real directory")
	}
	if info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("data directory must have mode 0700")
	}
	dir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	dbPath := filepath.Join(dir, "catalog.db")
	if dbInfo, statErr := os.Lstat(dbPath); statErr == nil && !dbInfo.Mode().IsRegular() {
		return nil, errors.New("catalog.db must be a regular file")
	} else if statErr != nil && !os.IsNotExist(statErr) {
		return nil, statErr
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(dbPath)}
	q := u.Query()
	q.Set("_busy_timeout", "5000")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(FULL)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = db.Close()
		}
	}()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err = setupDatabase(ctx, db); err != nil {
		return nil, err
	}
	if err = migrate(ctx, db); err != nil {
		return nil, err
	}
	if err = os.Chmod(dbPath, 0600); err != nil {
		return nil, err
	}
	var id string
	if err = db.QueryRowContext(ctx, "SELECT instance_id FROM instance WHERE singleton = 1").Scan(&id); err != nil {
		return nil, err
	}
	return &Catalog{DB: db, InstanceID: id, DataDir: dir}, nil
}

func (c *Catalog) Close() error { return c.DB.Close() }

type sqlRunner interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

const (
	busyRetryInitial = 10 * time.Millisecond
	busyRetryMax     = 250 * time.Millisecond
)

func isSQLiteBusy(err error) bool {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	switch sqliteErr.Code() & 0xff {
	case 5, 6: // SQLITE_BUSY, SQLITE_LOCKED
		return true
	default:
		return false
	}
}

func waitBusyRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func nextBusyBackoff(delay time.Duration) time.Duration {
	delay *= 2
	if delay > busyRetryMax {
		return busyRetryMax
	}
	return delay
}

func execWithBusyRetry(ctx context.Context, runner sqlRunner, statement string) error {
	backoff := busyRetryInitial
	for {
		_, err := runner.ExecContext(ctx, statement)
		if err == nil {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(err, ctxErr)
		}
		if !isSQLiteBusy(err) {
			return err
		}
		if waitErr := waitBusyRetry(ctx, backoff); waitErr != nil {
			return errors.Join(err, waitErr)
		}
		backoff = nextBusyBackoff(backoff)
	}
}

func setupDatabase(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("sqlite setup connection: %w", err)
	}
	defer conn.Close()
	for _, statement := range []string{"PRAGMA busy_timeout=5000", "PRAGMA foreign_keys=ON", "PRAGMA journal_mode=WAL", "PRAGMA synchronous=FULL"} {
		if err = execWithBusyRetry(ctx, conn, statement); err != nil {
			return fmt.Errorf("sqlite setup %q: %w", statement, err)
		}
	}
	return nil
}

func restoreForeignKeys(conn *sql.Conn) error {
	if _, err := conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON"); err != nil {
		return fmt.Errorf("restore foreign keys after catalog migration: %w", err)
	}
	return nil
}

func migrate(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("catalog migration connection: %w", err)
	}
	defer conn.Close()
	backoff := busyRetryInitial
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("catalog migration timeout: %w", ctxErr)
		}
		err = attemptMigration(ctx, conn)
		if err == nil {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("catalog migration: %w", errors.Join(err, ctxErr))
		}
		if !isSQLiteBusy(err) {
			return err
		}
		if waitErr := waitBusyRetry(ctx, backoff); waitErr != nil {
			return fmt.Errorf("catalog migration blocked by another process: %w", errors.Join(err, waitErr))
		}
		backoff = nextBusyBackoff(backoff)
	}
}

func attemptMigration(ctx context.Context, conn *sql.Conn) (err error) {
	var observed int
	if err = conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&observed); err != nil {
		return fmt.Errorf("read catalog schema version: %w", err)
	}
	if observed > SchemaVersion {
		return fmt.Errorf("catalog schema %d newer than supported %d", observed, SchemaVersion)
	}
	if observed == SchemaVersion {
		return nil
	}
	rebuild := observed < 18
	if rebuild {
		if _, err = conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
			return fmt.Errorf("disable foreign keys for catalog migration: %w", err)
		}
		defer func() {
			if restoreErr := restoreForeignKeys(conn); restoreErr != nil {
				err = errors.Join(err, restoreErr)
			}
		}()
	}
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("acquire catalog migration lock: %w", err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if _, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK"); rollbackErr != nil {
			err = errors.Join(err, fmt.Errorf("rollback catalog migration: %w", rollbackErr))
		}
	}()
	var version int
	if err = conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("reread catalog schema version: %w", err)
	}
	if version > SchemaVersion {
		return fmt.Errorf("catalog schema %d newer than supported %d", version, SchemaVersion)
	}
	if version == SchemaVersion {
		return nil
	}
	if version < 18 && !rebuild {
		return fmt.Errorf("catalog schema version changed unexpectedly from %d to %d", observed, version)
	}
	if err = applyMigrations(ctx, conn, version); err != nil {
		return err
	}
	if version < 18 {
		if err = checkMigrationForeignKeys(ctx, conn); err != nil {
			return err
		}
	}
	if _, err = conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", SchemaVersion)); err != nil {
		return err
	}
	if _, err = conn.ExecContext(context.Background(), "COMMIT"); err != nil {
		return fmt.Errorf("commit catalog migration: %w", err)
	}
	committed = true
	return nil
}

func applyMigrations(ctx context.Context, tx sqlRunner, version int) error {
	var err error
	if version < 1 {
		statements := []string{
			"CREATE TABLE IF NOT EXISTS instance (singleton INTEGER PRIMARY KEY CHECK (singleton=1), instance_id TEXT NOT NULL UNIQUE, created_at TEXT NOT NULL)",
			"CREATE TABLE IF NOT EXISTS sources (id TEXT PRIMARY KEY, kind TEXT NOT NULL, display_name TEXT NOT NULL, endpoint TEXT NOT NULL, secret_ref TEXT, settings_json TEXT NOT NULL, created_at TEXT NOT NULL)",
			"CREATE TABLE IF NOT EXISTS datasets (id TEXT PRIMARY KEY, source_id TEXT NOT NULL REFERENCES sources(id), display_name TEXT NOT NULL, locator TEXT NOT NULL)",
			"CREATE TABLE IF NOT EXISTS jobs (id TEXT PRIMARY KEY, dataset_id TEXT NOT NULL REFERENCES datasets(id), schedule_json TEXT NOT NULL, created_at TEXT NOT NULL)",
			"CREATE TABLE IF NOT EXISTS job_runs (id TEXT PRIMARY KEY, job_id TEXT NOT NULL REFERENCES jobs(id), state TEXT NOT NULL, started_at TEXT, finished_at TEXT, failure_code TEXT)",
			"CREATE TABLE IF NOT EXISTS snapshots (id TEXT PRIMARY KEY, dataset_id TEXT NOT NULL REFERENCES datasets(id), repository_id TEXT NOT NULL, state TEXT NOT NULL, manifest_ref TEXT NOT NULL, created_at TEXT NOT NULL)",
			"CREATE TABLE IF NOT EXISTS audit_events (id INTEGER PRIMARY KEY AUTOINCREMENT, occurred_at TEXT NOT NULL, actor TEXT NOT NULL, action TEXT NOT NULL, resource TEXT NOT NULL, metadata_json TEXT NOT NULL)",
			"CREATE INDEX IF NOT EXISTS snapshots_by_dataset_time ON snapshots(dataset_id,created_at DESC)",
			"CREATE INDEX IF NOT EXISTS runs_by_job ON job_runs(job_id,started_at DESC)",
		}
		for _, statement := range statements {
			if _, err = tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("v1 migration: %w", err)
			}
		}
		id, idErr := newUUID()
		if idErr != nil {
			return idErr
		}
		if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO instance(singleton,instance_id,created_at) VALUES(1,?,?)", id, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}

	if version < 2 {
		statements := []string{
			"CREATE TABLE users (id TEXT PRIMARY KEY, username TEXT NOT NULL UNIQUE COLLATE NOCASE, password_hash TEXT NOT NULL, role TEXT NOT NULL CHECK(role IN ('administrator','backup_operator','restore_operator','auditor','viewer')), disabled INTEGER NOT NULL DEFAULT 0 CHECK(disabled IN (0,1)), created_at TEXT NOT NULL)",
			"CREATE TABLE bootstrap (singleton INTEGER PRIMARY KEY CHECK(singleton=1), token_sha256 BLOB NOT NULL, expires_unix INTEGER NOT NULL)",
			"CREATE TABLE sessions (token_sha256 BLOB PRIMARY KEY, user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE, csrf_sha256 BLOB NOT NULL, expires_unix INTEGER NOT NULL, created_at TEXT NOT NULL)",
			"CREATE INDEX sessions_by_expiry ON sessions(expires_unix)",
			"CREATE TABLE vault_secrets (name TEXT PRIMARY KEY, version INTEGER NOT NULL, nonce BLOB NOT NULL, ciphertext BLOB NOT NULL, updated_at TEXT NOT NULL)",
			"CREATE INDEX audit_recent ON audit_events(id DESC)",
		}
		for _, statement := range statements {
			if _, err = tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("v2 migration: %w", err)
			}
		}
	}
	if version < 3 {
		if err = migrateSchedulerV3(ctx, tx); err != nil {
			return err
		}
	}
	if version < 4 {
		statements := []string{
			`CREATE TABLE file_snapshots (
    snapshot_id TEXT PRIMARY KEY REFERENCES snapshots(id) ON DELETE RESTRICT,
    source_id TEXT NOT NULL REFERENCES sources(id),
    restic_id TEXT NOT NULL,
    root_path TEXT NOT NULL,
    committed_at TEXT NOT NULL,
    verification TEXT NOT NULL,
    fidelity TEXT NOT NULL,
    consistency TEXT NOT NULL
   )`,
			"CREATE INDEX file_snapshots_by_source ON file_snapshots(source_id,committed_at DESC)",
		}
		for _, statement := range statements {
			if _, err = tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("v4 migration: %w", err)
			}
		}
	}
	if version < 5 {
		statements := []string{
			`CREATE TABLE storage_repositories (
      id TEXT PRIMARY KEY,
      display_name TEXT NOT NULL UNIQUE,
      path TEXT NOT NULL UNIQUE,
      mount_path TEXT NOT NULL DEFAULT '',
      created_at TEXT NOT NULL
   )`,
			`INSERT INTO storage_repositories(id,display_name,path,created_at)
     VALUES('primary','Встроенное хранилище','',CURRENT_TIMESTAMP)`,
			`CREATE TABLE schedule_repositories (
      schedule_id TEXT PRIMARY KEY REFERENCES schedule_entries(id) ON DELETE RESTRICT,
      repository_id TEXT NOT NULL REFERENCES storage_repositories(id) ON DELETE RESTRICT
   )`,
			`INSERT INTO schedule_repositories(schedule_id,repository_id) SELECT id,'primary' FROM schedule_entries WHERE kind='backup'`,
		}
		for _, statement := range statements {
			if _, err = tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("v5 storage migration: %w", err)
			}
		}
	}
	if version < 6 {
		statements := []string{
			`ALTER TABLE storage_repositories ADD COLUMN password_mode TEXT NOT NULL DEFAULT 'password' CHECK(password_mode IN ('password','no_password'))`,
			`CREATE TABLE system_settings (
     singleton INTEGER PRIMARY KEY CHECK(singleton=1),
     default_repository_password_mode TEXT NOT NULL CHECK(default_repository_password_mode IN ('password','no_password'))
   )`,
			`INSERT INTO system_settings(singleton,default_repository_password_mode) VALUES(1,'password')`,
		}
		for _, statement := range statements {
			if _, err = tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("v6 repository authentication migration: %w", err)
			}
		}
	}
	if version < 7 {
		if _, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schedule_profiles (
     id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, mode TEXT NOT NULL CHECK(mode IN ('interval','daily','weekly')),
     interval_minutes INTEGER NOT NULL DEFAULT 0, days_of_week TEXT NOT NULL DEFAULT '',
     hour INTEGER NOT NULL DEFAULT 0, minute INTEGER NOT NULL DEFAULT 0, timezone TEXT NOT NULL, created_at TEXT NOT NULL
  )`); err != nil {
			return fmt.Errorf("v7 profiles migration: %w", err)
		}
		columns := map[string]bool{}
		rows, queryErr := tx.QueryContext(ctx, `PRAGMA table_info(schedule_entries)`)
		if queryErr != nil {
			return queryErr
		}
		for rows.Next() {
			var cid, notNull, pk int
			var name, typ string
			var def sql.NullString
			if err = rows.Scan(&cid, &name, &typ, &notNull, &def, &pk); err != nil {
				_ = rows.Close()
				return err
			}
			columns[name] = true
		}
		if err = rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		if !columns["profile_id"] {
			if _, err = tx.ExecContext(ctx, `ALTER TABLE schedule_entries ADD COLUMN profile_id TEXT REFERENCES schedule_profiles(id) ON DELETE RESTRICT`); err != nil {
				return fmt.Errorf("v7 profile column: %w", err)
			}
		}
		if !columns["display_name"] {
			if _, err = tx.ExecContext(ctx, `ALTER TABLE schedule_entries ADD COLUMN display_name TEXT NOT NULL DEFAULT ''`); err != nil {
				return fmt.Errorf("v7 job name column: %w", err)
			}
		}
		if _, err = tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS schedule_entries_by_profile ON schedule_entries(profile_id)`); err != nil {
			return err
		}
	}
	if version < 8 {
		// Upgrades and migration fixtures may already have some v8 columns.
		columns := map[string]bool{}
		rows, queryErr := tx.QueryContext(ctx, `PRAGMA table_info(schedule_profiles)`)
		if queryErr != nil {
			return queryErr
		}
		for rows.Next() {
			var cid, notNull, pk int
			var name, typ string
			var def sql.NullString
			if err = rows.Scan(&cid, &name, &typ, &notNull, &def, &pk); err != nil {
				_ = rows.Close()
				return err
			}
			columns[name] = true
		}
		if err = rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		add := map[string]string{
			"start_at_unix":  "INTEGER NOT NULL DEFAULT 0",
			"interval_unit":  "TEXT NOT NULL DEFAULT 'minutes'",
			"interval_value": "INTEGER NOT NULL DEFAULT 0",
		}
		for _, key := range []string{"start_at_unix", "interval_unit", "interval_value"} {
			if !columns[key] {
				if _, err = tx.ExecContext(ctx, "ALTER TABLE schedule_profiles ADD COLUMN "+key+" "+add[key]); err != nil {
					return fmt.Errorf("v8 scheduling migration %s: %w", key, err)
				}
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE schedule_profiles SET
          start_at_unix=COALESCE((SELECT MIN(next_run_unix) FROM schedule_entries WHERE profile_id=schedule_profiles.id),0)
          WHERE start_at_unix=0`); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE schedule_profiles SET interval_value=interval_minutes
          WHERE interval_value=0 AND mode='interval'`); err != nil {
			return err
		}
	}
	if version < 9 {
		columns := map[string]bool{}
		rows, queryErr := tx.QueryContext(ctx, `PRAGMA table_info(schedule_profiles)`)
		if queryErr != nil {
			return queryErr
		}
		for rows.Next() {
			var cid, nn, pk int
			var name, typ string
			var def sql.NullString
			if err = rows.Scan(&cid, &name, &typ, &nn, &def, &pk); err != nil {
				_ = rows.Close()
				return err
			}
			columns[name] = true
		}
		if err = rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		if !columns["cron_expression"] {
			if _, err = tx.ExecContext(ctx, `ALTER TABLE schedule_profiles ADD COLUMN cron_expression TEXT NOT NULL DEFAULT ''`); err != nil {
				return fmt.Errorf("v9 cron migration: %w", err)
			}
		}
	}
	if version < 10 {
		if _, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS ssh_trusted_hosts(
            source_id TEXT PRIMARY KEY REFERENCES sources(id) ON DELETE CASCADE,
            server_address TEXT NOT NULL,
            public_key BLOB NOT NULL,
            fingerprint TEXT NOT NULL,
            first_seen TEXT NOT NULL
        )`); err != nil {
			return fmt.Errorf("v10 ssh host key migration: %w", err)
		}
	}
	if version < 11 {
		columns := map[string]bool{}
		rows, queryErr := tx.QueryContext(ctx, `PRAGMA table_info(schedule_entries)`)
		if queryErr != nil {
			return queryErr
		}
		for rows.Next() {
			var cid, notnull, pk int
			var name, typ string
			var def sql.NullString
			if err = rows.Scan(&cid, &name, &typ, &notnull, &def, &pk); err != nil {
				_ = rows.Close()
				return err
			}
			columns[name] = true
		}
		if err = rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		if !columns["manual_pending"] {
			if _, err = tx.ExecContext(ctx, `ALTER TABLE schedule_entries ADD COLUMN manual_pending INTEGER NOT NULL DEFAULT 0 CHECK(manual_pending IN (0,1))`); err != nil {
				return fmt.Errorf("v11 manual-run migration: %w", err)
			}
		}
	}
	if version < 12 {
		for _, column := range []struct{ name, definition string }{
			{"run_id", "TEXT REFERENCES schedule_runs(id)"},
			{"capture_duration_ms", "INTEGER CHECK(capture_duration_ms >= 0)"},
		} {
			var present bool
			if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('file_snapshots') WHERE name=?)", column.name).Scan(&present); err != nil {
				return err
			}
			if !present {
				if _, err = tx.ExecContext(ctx, "ALTER TABLE file_snapshots ADD COLUMN "+column.name+" "+column.definition); err != nil {
					return fmt.Errorf("v12 snapshot migration: %w", err)
				}
			}
		}
		for _, statement := range []string{
			"CREATE UNIQUE INDEX IF NOT EXISTS file_snapshots_by_run ON file_snapshots(run_id)",
			"UPDATE sources SET kind='smb' WHERE kind='smb1'",
		} {
			if _, err = tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("v12 snapshot and SMB migration: %w", err)
			}
		}
	}
	if version < 13 {
		if err = migrateVerificationV13(ctx, tx); err != nil {
			return err
		}
	}
	if version < 14 {
		var exists bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('verification_runs') WHERE name='selection')").Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err = tx.ExecContext(ctx, "ALTER TABLE verification_runs ADD COLUMN selection TEXT NOT NULL DEFAULT ''"); err != nil {
				return fmt.Errorf("v14 restore check migration: %w", err)
			}
		}
		if _, err = tx.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS schedule_repositories_by_storage ON schedule_repositories(repository_id)"); err != nil {
			return err
		}
	}
	if version < 15 {
		if err = migrateBackupQueue(ctx, tx); err != nil {
			return err
		}
	}
	if version < 16 {
		if _, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS source_access_checks (
    source_id TEXT PRIMARY KEY REFERENCES sources(id) ON DELETE CASCADE,
    status TEXT NOT NULL, hint TEXT NOT NULL, checked_at TEXT NOT NULL
  )`); err != nil {
			return fmt.Errorf("v16 source access checks: %w", err)
		}
	}
	if version < 17 {
		if err = migrateRetentionV17(ctx, tx); err != nil {
			return err
		}
	}
	if version < 18 {
		if err = migrateMaintenanceV18(ctx, tx); err != nil {
			return err
		}
	}
	if version < 19 {
		if err = migrateSnapshotNameEncodingV19(ctx, tx); err != nil {
			return err
		}
	}
	if version < 20 {
		if err = migrateBackupProgressV20(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}

func checkMigrationForeignKeys(ctx context.Context, tx sqlRunner) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	if rows.Next() {
		var table, parent string
		var rowid, fkid sql.NullInt64
		scanErr := rows.Scan(&table, &rowid, &parent, &fkid)
		closeErr := rows.Close()
		if scanErr != nil {
			return errors.Join(errors.New("foreign key check failed during migration"), scanErr, closeErr)
		}
		return errors.Join(fmt.Errorf("foreign key check failed during migration: %s -> %s", table, parent), closeErr)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	return rows.Close()
}

func newUUID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

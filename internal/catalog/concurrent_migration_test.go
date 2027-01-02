package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const openHelperDirEnv = "BACKUPHUB_CATALOG_OPEN_HELPER_DIR"
const openHelperStartEnv = "BACKUPHUB_CATALOG_OPEN_HELPER_START"

func prepareV18Catalog(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"INSERT INTO sources(id,kind,display_name,endpoint,settings_json,created_at) VALUES('old-source','local','Old source','','{}','2026-11-01T00:00:00Z')",
		"INSERT INTO datasets(id,source_id,display_name,locator) VALUES('old-source','old-source','Old source','/old')",
		"INSERT INTO snapshots(id,dataset_id,repository_id,state,manifest_ref,created_at) VALUES('old-snapshot','old-source','primary','committed','marker','2026-11-01T00:00:00Z')",
		"INSERT INTO file_snapshots(snapshot_id,source_id,restic_id,root_path,committed_at,verification,fidelity,consistency,name_encoding) VALUES('old-snapshot','old-source','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','/old','2026-11-01T00:00:00Z','data_sha256_verified','basic_metadata','best_effort','')",
		"INSERT INTO schedule_runs(id,schedule_id,state,started_at,failure_code,attempt,progress_json) VALUES('old-run','old-job','failed','2026-12-01T00:00:00Z','source_unavailable',1,'')",
		"ALTER TABLE file_snapshots DROP COLUMN name_encoding",
		"ALTER TABLE schedule_runs DROP COLUMN progress_json",
		"PRAGMA user_version=18",
	} {
		if _, err = c.DB.Exec(statement); err != nil {
			_ = c.Close()
			t.Fatalf("prepare v18 fixture: %v", err)
		}
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

func prepareV19Catalog(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"INSERT INTO sources(id,kind,display_name,endpoint,settings_json,created_at) VALUES('old-source','local','Old source','','{}','2026-11-01T00:00:00Z')",
		"INSERT INTO datasets(id,source_id,display_name,locator) VALUES('old-source','old-source','Old source','/old')",
		"INSERT INTO snapshots(id,dataset_id,repository_id,state,manifest_ref,created_at) VALUES('old-snapshot','old-source','primary','committed','marker','2026-11-01T00:00:00Z')",
		"INSERT INTO file_snapshots(snapshot_id,source_id,restic_id,root_path,committed_at,verification,fidelity,consistency,name_encoding) VALUES('old-snapshot','old-source','bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','/old','2026-11-01T00:00:00Z','data_sha256_verified','basic_metadata','best_effort','')",
		"INSERT INTO schedule_runs(id,schedule_id,state,started_at,failure_code,attempt) VALUES('old-run','old-job','failed','2026-12-01T00:00:00Z','source_unavailable',1)",
		"ALTER TABLE schedule_runs DROP COLUMN progress_json",
		"PRAGMA user_version=19",
	} {
		if _, err = c.DB.Exec(statement); err != nil {
			_ = c.Close()
			t.Fatalf("prepare v19 fixture: %v", err)
		}
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

func verifyMigratedFixture(t *testing.T, dir, resticID string) {
	t.Helper()
	migrated, err := Open(dir)
	if err != nil {
		t.Fatalf("open migrated catalog: %v", err)
	}
	defer migrated.Close()
	var version int
	if err = migrated.DB.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != SchemaVersion {
		t.Fatalf("schema version=%d err=%v", version, err)
	}
	var progress, state, code, encoding, gotRestic string
	if err = migrated.DB.QueryRow("SELECT progress_json,state,failure_code FROM schedule_runs WHERE id='old-run'").Scan(&progress, &state, &code); err != nil {
		t.Fatalf("existing run lost: %v", err)
	}
	if progress != "" || state != "failed" || code != "source_unavailable" {
		t.Fatalf("existing run changed: progress=%q state=%q code=%q", progress, state, code)
	}
	if err = migrated.DB.QueryRow("SELECT name_encoding,restic_id FROM file_snapshots WHERE snapshot_id='old-snapshot'").Scan(&encoding, &gotRestic); err != nil {
		t.Fatalf("existing snapshot lost: %v", err)
	}
	if encoding != "" || gotRestic != resticID {
		t.Fatalf("existing snapshot changed: encoding=%q restic=%q", encoding, gotRestic)
	}
}

func openConcurrently(t *testing.T, dir string, workers int) {
	t.Helper()
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			c, err := Open(dir)
			if err != nil {
				errs <- err
				return
			}
			if err = c.Close(); err != nil {
				errs <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	var failures []error
	for err := range errs {
		failures = append(failures, err)
	}
	if len(failures) > 0 {
		t.Fatalf("concurrent Open failed: %v", errors.Join(failures...))
	}
}

func TestConcurrentOpenV18MigrationRepeated(t *testing.T) {
	const resticID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for iteration := 0; iteration < 10; iteration++ {
		dir := prepareV18Catalog(t)
		openConcurrently(t, dir, 2)
		openConcurrently(t, dir, 2)
		verifyMigratedFixture(t, dir, resticID)
	}
}

func TestConcurrentOpenV19MigrationRepeated(t *testing.T) {
	const resticID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for iteration := 0; iteration < 5; iteration++ {
		dir := prepareV19Catalog(t)
		openConcurrently(t, dir, 2)
		openConcurrently(t, dir, 2)
		verifyMigratedFixture(t, dir, resticID)
	}
}

func TestConcurrentOpenFreshCatalogRepeated(t *testing.T) {
	for iteration := 0; iteration < 5; iteration++ {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		openConcurrently(t, dir, 4)
		c, err := Open(dir)
		if err != nil {
			t.Fatalf("open fresh catalog: %v", err)
		}
		var instances, version int
		if err = c.DB.QueryRow("SELECT COUNT(*) FROM instance").Scan(&instances); err != nil || instances != 1 {
			_ = c.Close()
			t.Fatalf("instance rows=%d err=%v", instances, err)
		}
		if err = c.DB.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != SchemaVersion {
			_ = c.Close()
			t.Fatalf("version=%d err=%v", version, err)
		}
		_ = c.Close()
	}
}

func TestConcurrentOpenLegacyV17Migration(t *testing.T) {
	for iteration := 0; iteration < 3; iteration++ {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		c, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.DB.Exec("INSERT INTO sources(id,kind,display_name,endpoint,settings_json,created_at) VALUES('legacy-v17','local','Legacy','','{}','2026-11-01T00:00:00Z')"); err != nil {
			_ = c.Close()
			t.Fatal(err)
		}
		downgradeCatalogToV17(t, c)
		if err = c.Close(); err != nil {
			t.Fatal(err)
		}
		openConcurrently(t, dir, 2)
		migrated, err := Open(dir)
		if err != nil {
			t.Fatalf("open migrated v17 catalog: %v", err)
		}
		var version, sources int
		if err = migrated.DB.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != SchemaVersion {
			_ = migrated.Close()
			t.Fatalf("version=%d err=%v", version, err)
		}
		if err = migrated.DB.QueryRow("SELECT COUNT(*) FROM sources WHERE id='legacy-v17'").Scan(&sources); err != nil || sources != 1 {
			_ = migrated.Close()
			t.Fatalf("legacy data lost: %d err=%v", sources, err)
		}
		_ = migrated.Close()
	}
}

func TestCatalogOpenSubprocessHelper(t *testing.T) {
	dir := os.Getenv(openHelperDirEnv)
	if dir == "" {
		return
	}
	if raw := os.Getenv(openHelperStartEnv); raw != "" {
		nanos, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			fmt.Fprintln(os.Stderr, "bad helper start time:", err)
			os.Exit(2)
		}
		if wait := time.Until(time.Unix(0, nanos)); wait > 0 {
			time.Sleep(wait)
		}
	}
	c, err := Open(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open failed:", err)
		os.Exit(3)
	}
	defer c.Close()
	var version int
	if err = c.DB.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != SchemaVersion {
		fmt.Fprintf(os.Stderr, "bad schema version %d: %v\n", version, err)
		os.Exit(4)
	}
}

func TestConcurrentOpenAcrossSeparateProcesses(t *testing.T) {
	const resticID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for iteration := 0; iteration < 3; iteration++ {
		startAt := strconv.FormatInt(time.Now().Add(700*time.Millisecond).UnixNano(), 10)
		dir := prepareV18Catalog(t)
		const workers = 4
		cmds := make([]*exec.Cmd, workers)
		buffers := make([]*bytes.Buffer, workers)
		for i := range cmds {
			cmd := exec.Command(os.Args[0], "-test.run=^TestCatalogOpenSubprocessHelper$", "-test.count=1")
			buf := &bytes.Buffer{}
			cmd.Stdout = buf
			cmd.Stderr = buf
			cmd.Env = append(os.Environ(),
				openHelperDirEnv+"="+dir,
				openHelperStartEnv+"="+startAt,
			)
			cmds[i] = cmd
			buffers[i] = buf
		}
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for i := range cmds {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if err := cmds[i].Start(); err != nil {
					errs <- fmt.Errorf("start helper %d: %w", i, err)
					return
				}
				if err := cmds[i].Wait(); err != nil {
					errs <- fmt.Errorf("helper %d: %w: %s", i, err, buffers[i].String())
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("separate-process concurrent Open (iteration %d): %v", iteration, err)
		}
		verifyMigratedFixture(t, dir, resticID)
	}
}

func TestConcurrentOpenMigrationFailureRollsBackForAllCallers(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.DB.Exec("INSERT INTO sources(id,kind,display_name,endpoint,settings_json,created_at) VALUES('keep-source','local','Keep source','','{}','2026-12-20T12:00:00Z')"); err != nil {
		_ = c.Close()
		t.Fatal(err)
	}
	downgradeCatalogToV17(t, c)
	if _, err = c.DB.Exec("PRAGMA foreign_keys=OFF"); err != nil {
		_ = c.Close()
		t.Fatal(err)
	}
	if _, err = c.DB.Exec("INSERT INTO verification_runs(id,repository_id,snapshot_id,kind,state,queued_at) VALUES('broken-fk','missing-storage',NULL,'metadata','passed',1000)"); err != nil {
		_ = c.Close()
		t.Fatal(err)
	}
	if _, err = c.DB.Exec("PRAGMA foreign_keys=ON"); err != nil {
		_ = c.Close()
		t.Fatal(err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			opened, openErr := Open(dir)
			if opened != nil {
				_ = opened.Close()
			}
			errs <- openErr
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for openErr := range errs {
		if openErr == nil || !bytes.Contains([]byte(openErr.Error()), []byte("foreign key check failed during migration")) {
			t.Fatalf("migration failure not reported atomically: %v", openErr)
		}
	}
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var version, restoreTables, sourceRows, brokenRows int
	if err = raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 17 {
		t.Fatalf("version changed after concurrent migration failure: %d err=%v", version, err)
	}
	if err = raw.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='restore_runs'").Scan(&restoreTables); err != nil || restoreTables != 0 {
		t.Fatalf("partial schema survived rollback: %d err=%v", restoreTables, err)
	}
	if err = raw.QueryRow("SELECT COUNT(*) FROM sources WHERE id='keep-source'").Scan(&sourceRows); err != nil || sourceRows != 1 {
		t.Fatalf("existing data lost after rollback: %d err=%v", sourceRows, err)
	}
	if err = raw.QueryRow("SELECT COUNT(*) FROM verification_runs WHERE id='broken-fk'").Scan(&brokenRows); err != nil || brokenRows != 1 {
		t.Fatalf("broken fixture row changed after rollback: %d err=%v", brokenRows, err)
	}
}

func TestOpenWaitsForConcurrentWriteLockThenSucceeds(t *testing.T) {
	const resticID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	dir := prepareV18Catalog(t)
	dbPath := filepath.Join(dir, "catalog.db")
	holder, err := sql.Open("sqlite", "file:"+dbPath+"?_busy_timeout=0")
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	holder.SetMaxOpenConns(1)
	if _, err = holder.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(250 * time.Millisecond)
		_, _ = holder.Exec("ROLLBACK")
		close(released)
	}()
	c, err := Open(dir)
	if err != nil {
		t.Fatalf("Open did not wait for concurrent write lock: %v", err)
	}
	_ = c.Close()
	<-released
	verifyMigratedFixture(t, dir, resticID)
}

func TestOpenBusyWaitIsBoundedAndRollsBack(t *testing.T) {
	dir := prepareV18Catalog(t)
	dbPath := filepath.Join(dir, "catalog.db")
	holder, err := sql.Open("sqlite", "file:"+dbPath+"?_busy_timeout=0")
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	holder.SetMaxOpenConns(1)
	if _, err = holder.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer holder.Exec("ROLLBACK")

	subject, err := sql.Open("sqlite", "file:"+dbPath+"?_busy_timeout=5000&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer subject.Close()
	subject.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	started := time.Now()
	err = migrate(ctx, subject)
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("migrate succeeded while another connection held the write lock")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("migrate did not respect bounded wait: %v", elapsed)
	}
	if !stringsContainsLockedOrTimeout(err) {
		t.Fatalf("unexpected error: %v", err)
	}
	var version, foreignKeys int
	if err = subject.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 18 {
		t.Fatalf("user_version changed after failed migration: %d err=%v", version, err)
	}
	if err = subject.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		t.Fatalf("foreign_keys not restored: %d err=%v", foreignKeys, err)
	}
}

func stringsContainsLockedOrTimeout(err error) bool {
	text := err.Error()
	for _, marker := range []string{"locked", "busy", "deadline", "timeout"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/mirivlad/BackupHub/internal/auth"
	"github.com/mirivlad/BackupHub/internal/backup"
	"github.com/mirivlad/BackupHub/internal/vault"
)

func TestRetentionAndPruneHTTPContracts(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("Restic unavailable")
	}
	_, c := testServer(t)
	defer c.Close()
	ctx := context.Background()
	v, err := vault.Open(c)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := backup.New(ctx, c, v, "", "")
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithBackup(c, v, svc)
	token, _, err := auth.New(c).IssueBootstrap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	user, err := auth.New(c).CreateAdmin(ctx, token, "admin", "a-long-correct-test-password")
	if err != nil {
		t.Fatal(err)
	}
	login := request(t, h, "POST", "/api/v1/auth/login", `{"username":"admin","password":"a-long-correct-test-password"}`)
	if login.Code != 200 {
		t.Fatalf("login: %d", login.Code)
	}
	var csrf string
	for _, cookie := range login.Result().Cookies() {
		if cookie.Name == csrfCookie {
			csrf = cookie.Value
		}
	}
	source, err := svc.Create(ctx, backup.CreateSource{Name: "HTTP retention", Kind: "local", Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	job, err := svc.CreateJob(ctx, backup.CreateBackupJob{
		Name: "HTTP retention job", SourceID: source.ID, RepositoryID: backup.PrimaryStorageID,
		Schedule: backup.ScheduleProfile{Mode: "interval", IntervalUnit: "minutes", IntervalValue: 5, FirstRun: "2099-01-01T02:00", Timezone: "UTC"},
	})
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/backup/jobs/" + job.ID + "/retention"
	send := func(method, url, body string, withCookies, withCSRF bool, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		if withCookies {
			for _, cookie := range login.Result().Cookies() {
				r.AddCookie(cookie)
			}
		}
		if withCSRF {
			r.Header.Set("X-BackupHub-CSRF", csrf)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, url, w.Code, want, w.Body.String())
		}
		return w
	}
	send("GET", base, "", false, false, http.StatusUnauthorized)
	send("GET", base, "", true, false, http.StatusOK)
	send("PUT", base, `{"enabled":true,"keep_last":1,"timezone":"UTC"}`, true, false, http.StatusForbidden)
	zeroPolicy := send("PUT", base, `{"enabled":true,"keep_last":0,"timezone":"UTC"}`, true, true, http.StatusOK)
	var zeroStatus backup.JobRetentionStatus
	if err = json.Unmarshal(zeroPolicy.Body.Bytes(), &zeroStatus); err != nil || !zeroStatus.Policy.Enabled || zeroStatus.Policy.KeepLast != 0 {
		t.Fatalf("unexpected explicit zero policy: %+v %v", zeroStatus, err)
	}
	saved := send("PUT", base, `{"enabled":true,"keep_last":1,"timezone":"UTC","schedule_interval_hours":0}`, true, true, http.StatusOK)
	var status backup.JobRetentionStatus
	if err = json.Unmarshal(saved.Body.Bytes(), &status); err != nil || !status.Policy.Enabled || status.Policy.KeepLast != 1 {
		t.Fatalf("unexpected saved status: %+v %v", status, err)
	}
	send("POST", base+"/preview", `{"enabled":true,"keep_last":1,"timezone":"UTC"}`, true, true, http.StatusOK)
	queued := send("POST", base+"/run", "", true, true, http.StatusAccepted)
	var run backup.RetentionRun
	if err = json.Unmarshal(queued.Body.Bytes(), &run); err != nil || run.State != "queued" {
		t.Fatalf("unexpected queued run: %+v %v", run, err)
	}
	send("POST", base+"/run", "", true, true, http.StatusConflict)
	if _, err = c.DB.ExecContext(ctx, "UPDATE retention_runs SET state='running',started_at=1 WHERE id=?", run.ID); err != nil {
		t.Fatal(err)
	}
	conflictPolicy := send("PUT", base, `{"enabled":false,"keep_last":0,"timezone":"UTC"}`, true, true, http.StatusConflict)
	if !strings.Contains(conflictPolicy.Body.String(), "ротация хранения выполняется") {
		t.Fatalf("unclear running retention policy conflict: %s", conflictPolicy.Body.String())
	}
	jobUpdate := `{"name":"Conflict job","source_id":"` + source.ID + `","repository_id":"primary","schedule":{"mode":"interval","interval_value":5,"interval_unit":"minutes","first_run":"2099-01-01T02:00","timezone":"UTC"}}`
	conflictJob := send("PUT", "/api/v1/backup/jobs/"+job.ID, jobUpdate, true, true, http.StatusConflict)
	if !strings.Contains(conflictJob.Body.String(), "ротация хранения выполняется") {
		t.Fatalf("unclear running retention job conflict: %s", conflictJob.Body.String())
	}
	prune := send("POST", "/api/v1/backup/storages/primary/prune", "", true, true, http.StatusAccepted)
	var pruneRun backup.PruneRun
	if err = json.Unmarshal(prune.Body.Bytes(), &pruneRun); err != nil || pruneRun.State != "queued" {
		t.Fatalf("unexpected prune: %+v %v", pruneRun, err)
	}
	send("POST", "/api/v1/backup/storages/primary/prune", "", true, true, http.StatusConflict)
	checks := send("GET", "/api/v1/backup/storages/primary/checks", "", true, false, http.StatusOK)
	var storageChecks backup.StorageChecks
	if err = json.Unmarshal(checks.Body.Bytes(), &storageChecks); err != nil || len(storageChecks.Prunes) != 1 || storageChecks.Prunes[0].ID != pruneRun.ID {
		t.Fatalf("prune queue missing from storage checks: %+v %v", storageChecks, err)
	}
	audit := request(t, h, "GET", "/api/v1/audit", "", login.Result().Cookies()...)
	if audit.Code != 200 || !strings.Contains(audit.Body.String(), "job.retention_queued") || !strings.Contains(audit.Body.String(), "storage.prune_queued") {
		t.Fatalf("retention actions missing from audit: %d %s", audit.Code, audit.Body.String())
	}
	// A snapshot whose manifest/data are already absent from Restic cannot be
	// pinned as a complete copy; the API returns a clear 409 conflict.
	fakeResticID := strings.Repeat("a", 64)
	fakeMarkerID := strings.Repeat("b", 64)
	if _, err = c.DB.ExecContext(ctx, `INSERT INTO snapshots(id,dataset_id,repository_id,state,manifest_ref,created_at)
		VALUES('pin-http-snapshot',?, 'primary','committed',?,'2026-12-14T12:00:00Z')`, source.ID, fakeMarkerID); err != nil {
		t.Fatal(err)
	}
	if _, err = c.DB.ExecContext(ctx, `INSERT INTO file_snapshots(snapshot_id,source_id,restic_id,root_path,committed_at,verification,fidelity,consistency)
		VALUES('pin-http-snapshot',?,?, '/tmp/fixture','2026-12-14T12:00:00Z','data_sha256_verified','basic_metadata','best_effort')`, source.ID, fakeResticID); err != nil {
		t.Fatal(err)
	}
	pinConflict := send("PUT", "/api/v1/backup/snapshots/pin-http-snapshot/pin", `{"pinned":true}`, true, true, http.StatusConflict)
	if !strings.Contains(pinConflict.Body.String(), "частично удалён") {
		t.Fatalf("unclear partial pin conflict: %s", pinConflict.Body.String())
	}
	if _, err = c.DB.ExecContext(ctx, "UPDATE users SET role='backup_operator' WHERE id=?", user.ID); err != nil {
		t.Fatal(err)
	}
	send("PUT", base, `{"enabled":false,"keep_last":0,"timezone":"UTC"}`, true, true, http.StatusForbidden)
	send("POST", "/api/v1/backup/storages/primary/prune", "", true, true, http.StatusForbidden)
}

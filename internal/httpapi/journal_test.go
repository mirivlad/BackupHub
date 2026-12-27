package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mirivlad/BackupHub/internal/auth"
	"github.com/mirivlad/BackupHub/internal/backup"
	"github.com/mirivlad/BackupHub/internal/vault"
)

func fakeResticBinary(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	script := `#!/bin/sh
repo=""
args=""
while [ $# -gt 0 ]; do
  case "$1" in
    --repo) repo="$2"; shift 2;;
    --password-file) shift 2;;
    --no-cache|--insecure-no-password) shift;;
    *) args="$args $1"; shift;;
  esac
done
case "$args" in
  *init*) mkdir -p "$repo"; echo config > "$repo/config";;
  *snapshots*--json*) echo '[]';;
  *"cat config"*) echo config;;
  *) echo '[]';;
esac
`
	path := filepath.Join(bin, "restic")
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestExecutionJournalAPIFiltersPaginationAndAuth(t *testing.T) {
	ctx := context.Background()
	_, c := testServer(t)
	defer c.Close()
	fakeResticBinary(t)
	v, err := vault.Open(c)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := backup.New(ctx, c, v, "", "")
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithBackup(c, v, svc)
	path := "/api/v1/backup/journal"
	if code := request(t, h, http.MethodGet, path, "").Code; code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated journal status: %d", code)
	}
	token, _, err := auth.New(c).IssueBootstrap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]string{
		"bootstrap_token": token, "username": "admin", "password": "journal-api-test-password",
	})
	if res := request(t, h, http.MethodPost, "/api/v1/setup/admin", string(payload)); res.Code != http.StatusCreated {
		t.Fatalf("bootstrap: %d %s", res.Code, res.Body.String())
	}
	login := `{"username":"admin","password":"journal-api-test-password"}`
	res := request(t, h, http.MethodPost, "/api/v1/auth/login", login)
	if res.Code != http.StatusOK {
		t.Fatalf("login: %d", res.Code)
	}
	cookies := res.Result().Cookies()
	now := time.Now().UTC().UnixMilli()
	if _, err = c.DB.ExecContext(ctx, `INSERT INTO prune_runs(id,repository_id,trigger,origin,state,created_at,finished_at,attempts,retry_pending,next_attempt_at,detail,notes)
		VALUES('http-prune','primary','manual','retention','failed',?,?,2,1,?,'Restic prune не выполнен: тест.','Ожидание повтора.')`,
		now, now, now+1000); err != nil {
		t.Fatal(err)
	}
	started := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339Nano)
	finished := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO sources(id,kind,display_name,endpoint,settings_json,created_at) VALUES('hist-source','local','Current source name','','{}',?)`, []any{started}},
		{`INSERT INTO datasets(id,source_id,display_name,locator) VALUES('hist-dataset','hist-source','Current dataset','')`, nil},
		{`INSERT INTO schedule_entries(id,dataset_id,kind,interval_seconds,next_run_unix,enabled,created_at,display_name,retry_count,retry_interval_minutes)
			VALUES('hist-job','hist-dataset','backup',300,1,1,?,'Current changed job',3,30)`, []any{started}},
		{`INSERT INTO schedule_repositories(schedule_id,repository_id) VALUES('hist-job','primary')`, nil},
		{`INSERT INTO backup_operations(id,schedule_id,trigger,requested_unix,planned_unix,state,attempt,ready_unix,failure_code)
			VALUES('hist-op','hist-job','manual',?,?,'waiting',1,?, 'source_unavailable')`, []any{time.Now().Unix() - 120, time.Now().Unix() - 120, time.Now().Unix() + 60}},
		{`INSERT INTO schedule_runs(id,schedule_id,state,started_at,finished_at,failure_code,operation_id,attempt,failure_stage,failure_detail,
			job_name,source_id,source_name,repository_id,repository_name)
			VALUES('hist-run','hist-job','waiting_for_source',?,?,'source_unavailable','hist-op',1,'preflight','Источник временно недоступен.',
			'Historical job','hist-source','Historical source','primary','Historical storage')`, []any{started, finished}},
		{`UPDATE backup_operations SET last_run_id='hist-run' WHERE id='hist-op'`, nil},
		{`INSERT INTO verification_runs(id,repository_id,snapshot_id,kind,state,queued_at,started_at,finished_at,detail,files,bytes,selection,trigger,
			job_id,job_name,source_id,source_name,repository_name)
			VALUES('hist-check','primary','gone-snapshot','restore','passed',?,?,?,'ok',1,10,'proof.txt','manual',
			'hist-job','Historical job','hist-source','Historical source','Historical storage')`, []any{now, now, now + 1000}},
	} {
		if _, err = c.DB.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	res = request(t, h, http.MethodGet, path+"?type=prune&state=failed&sort=time&order=asc&limit=1&offset=0", "", cookies...)
	if res.Code != http.StatusOK {
		t.Fatalf("journal page: %d %s", res.Code, res.Body.String())
	}
	var page backup.ExecutionJournalPage
	if err = json.Unmarshal(res.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Items) != 1 || page.Limit != 1 || page.Offset != 0 {
		t.Fatalf("unexpected journal page: %+v", page)
	}
	item := page.Items[0]
	if item.ID != "http-prune" || item.Type != "prune" || item.State != "failed" || !item.RetryPending ||
		item.Origin != "retention" || item.Attempts != 2 || item.Detail != "Restic prune не выполнен: тест." ||
		item.Notes != "Ожидание повтора." {
		t.Fatalf("unexpected journal item: %+v", item)
	}
	backupPage := request(t, h, http.MethodGet, path+"?type=backup&job_id=hist-job&sort=time&order=asc&limit=1&offset=0", "", cookies...)
	if backupPage.Code != http.StatusOK {
		t.Fatalf("historical backup journal response: %d %s", backupPage.Code, backupPage.Body.String())
	}
	var history backup.ExecutionJournalPage
	if err = json.Unmarshal(backupPage.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	if history.Total != 2 || len(history.Items) != 1 || history.Items[0].ID != "hist-run" || history.Items[0].State != "failed" ||
		history.Items[0].RetryPending || history.Items[0].NextAttemptAt != nil ||
		history.Items[0].JobID != "hist-job" || history.Items[0].JobName != "Historical job" ||
		history.Items[0].SourceID != "hist-source" || history.Items[0].SourceName != "Historical source" ||
		history.Items[0].RepositoryID != "primary" || history.Items[0].RepositoryName != "Historical storage" {
		t.Fatalf("historical failed attempt was rewritten or used current job settings: %+v", history)
	}
	nextPage := request(t, h, http.MethodGet, path+"?type=backup&job_id=hist-job&sort=time&order=asc&limit=1&offset=1", "", cookies...)
	if nextPage.Code != http.StatusOK {
		t.Fatalf("second journal page response: %d %s", nextPage.Code, nextPage.Body.String())
	}
	if err = json.Unmarshal(nextPage.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	if history.Total != 2 || len(history.Items) != 1 || history.Items[0].ID != "waiting:hist-op" {
		t.Fatalf("pagination did not preserve stable order/count: %+v", history)
	}
	waitingPage := request(t, h, http.MethodGet, path+"?type=backup&job_id=hist-job&state=waiting&limit=10&offset=0", "", cookies...)
	if waitingPage.Code != http.StatusOK {
		t.Fatalf("waiting journal response: %d %s", waitingPage.Code, waitingPage.Body.String())
	}
	if err = json.Unmarshal(waitingPage.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	if history.Total != 1 || len(history.Items) != 1 || history.Items[0].ID != "waiting:hist-op" ||
		!history.Items[0].RetryPending || history.Items[0].NextAttemptAt == nil || history.Items[0].OperationID != "hist-op" ||
		history.Items[0].JobName != "Historical job" || history.Items[0].RepositoryName != "Historical storage" {
		t.Fatalf("waiting retry row is missing historical metadata: %+v", history)
	}
	restorePage := request(t, h, http.MethodGet, path+"?type=restore&job_id=hist-job&limit=10", "", cookies...)
	if restorePage.Code != http.StatusOK {
		t.Fatalf("historical restore journal response: %d %s", restorePage.Code, restorePage.Body.String())
	}
	if err = json.Unmarshal(restorePage.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	if history.Total != 1 || len(history.Items) != 1 || history.Items[0].ID != "hist-check" ||
		history.Items[0].SnapshotID != "gone-snapshot" || history.Items[0].SnapshotAvailable ||
		history.Items[0].JobName != "Historical job" || history.Items[0].SourceName != "Historical source" ||
		history.Items[0].RepositoryName != "Historical storage" {
		t.Fatalf("deleted snapshot history or labels were lost: %+v", history)
	}
	res = request(t, h, http.MethodGet, path+"?limit=101", "", cookies...)
	if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "Некорректные параметры журнала выполнения") {
		t.Fatalf("invalid limit response: %d %s", res.Code, res.Body.String())
	}
	res = request(t, h, http.MethodGet, path+"?type=unknown", "", cookies...)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("invalid type filter response: %d %s", res.Code, res.Body.String())
	}
	res = request(t, h, http.MethodPost, path, "", cookies...)
	if res.Code != http.StatusForbidden {
		t.Fatalf("journal POST without CSRF status: %d", res.Code)
	}
}

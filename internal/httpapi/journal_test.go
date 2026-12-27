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

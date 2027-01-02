package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/mirivlad/BackupHub/internal/auth"
	"github.com/mirivlad/BackupHub/internal/backup"
	"github.com/mirivlad/BackupHub/internal/domain"
	"github.com/mirivlad/BackupHub/internal/vault"
)

func TestProgressExposedInJobsRunsAndJournal(t *testing.T) {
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
	token, _, err := auth.New(c).IssueBootstrap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]string{
		"bootstrap_token": token, "username": "admin", "password": "progress-api-test-password",
	})
	if res := request(t, h, http.MethodPost, "/api/v1/setup/admin", string(payload)); res.Code != http.StatusCreated {
		t.Fatalf("bootstrap: %d %s", res.Code, res.Body.String())
	}
	login := request(t, h, http.MethodPost, "/api/v1/auth/login", `{"username":"admin","password":"progress-api-test-password"}`)
	if login.Code != http.StatusOK {
		t.Fatalf("login: %d %s", login.Code, login.Body.String())
	}
	cookies := login.Result().Cookies()
	src, err := svc.Create(ctx, backup.CreateSource{Name: "progress source", Kind: "local", Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	job, err := svc.CreateJob(ctx, backup.CreateBackupJob{Name: "progress job", SourceID: src.ID, RepositoryID: "primary",
		Schedule: backup.ScheduleProfile{Mode: "daily", Timezone: "UTC", FirstRun: "2099-01-01T02:00"}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	total := uint64(10000)
	// Deliberately stale percentage: API must derive it from bytes/total.
	percent := 0.5
	speed := 1234.5
	eta := int64(6)
	progress := domain.BackupProgress{
		Version: domain.ProgressVersion, Phase: "read", SourceKind: "sftp", Transport: "staging",
		UpdatedAt: now, Phases: []domain.ProgressPhase{
			{Key: "prepare", State: domain.ProgressDone},
			{Key: "read", State: domain.ProgressRunning, Bytes: 2500, Files: 2, TotalBytes: &total, Percent: &percent,
				SpeedBPS: speed, ETASeconds: &eta, CurrentPath: "folder/long-file.txt", LastProgressAt: &now},
			{Key: "restic", State: domain.ProgressPending},
			{Key: "verify", State: domain.ProgressPending},
			{Key: "publish", State: domain.ProgressPending},
		},
	}
	raw, _ := json.Marshal(progress)
	if _, err = c.DB.ExecContext(ctx, `INSERT INTO schedule_runs(id,schedule_id,state,started_at,attempt,
		job_name,source_id,source_name,repository_id,repository_name,progress_json)
		VALUES('active-run',?,'capturing',?,1,'progress job',?,'progress source','primary','Встроенное хранилище',?)`,
		job.ID, now.Format(time.RFC3339Nano), src.ID, string(raw)); err != nil {
		t.Fatal(err)
	}
	if _, err = c.DB.ExecContext(ctx, `UPDATE schedule_entries SET active_run_id='active-run' WHERE id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	check := func(path string, extract func([]byte) *domain.BackupProgress) {
		t.Helper()
		res := request(t, h, http.MethodGet, path, "", cookies...)
		if res.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, res.Code, res.Body.String())
		}
		got := extract(res.Body.Bytes())
		if got == nil || got.Transport != "staging" || got.SourceKind != "sftp" || len(got.Phases) != 5 {
			t.Fatalf("%s: missing progress: %s", path, res.Body.String())
		}
		read := got.Phases[1]
		if read.Bytes != 2500 || read.CurrentPath != "folder/long-file.txt" || read.SpeedBPS != speed ||
			read.ETASeconds == nil || *read.ETASeconds != eta || read.Percent == nil || *read.Percent != 0.25 {
			t.Fatalf("%s: wrong read progress: %+v", path, read)
		}
	}
	check("/api/v1/backup/jobs", func(body []byte) *domain.BackupProgress {
		var out struct {
			Jobs []struct {
				Progress *domain.BackupProgress `json:"progress"`
			} `json:"jobs"`
		}
		if json.Unmarshal(body, &out) != nil || len(out.Jobs) != 1 {
			t.Fatalf("jobs response: %s", body)
		}
		return out.Jobs[0].Progress
	})
	check("/api/v1/backup/runs", func(body []byte) *domain.BackupProgress {
		var out struct {
			Runs []struct {
				Progress *domain.BackupProgress `json:"progress"`
			} `json:"runs"`
		}
		if json.Unmarshal(body, &out) != nil || len(out.Runs) == 0 {
			t.Fatalf("runs response: %s", body)
		}
		return out.Runs[0].Progress
	})
	check("/api/v1/backup/journal?type=backup", func(body []byte) *domain.BackupProgress {
		var out struct {
			Items []struct {
				Progress *domain.BackupProgress `json:"backup_progress"`
			} `json:"items"`
		}
		if json.Unmarshal(body, &out) != nil || len(out.Items) != 1 {
			t.Fatalf("journal response: %s", body)
		}
		return out.Items[0].Progress
	})
	if _, err = c.DB.ExecContext(ctx, `UPDATE schedule_runs SET progress_json='{broken' WHERE id='active-run'`); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/backup/jobs", "/api/v1/backup/runs", "/api/v1/backup/journal?type=backup"} {
		res := request(t, h, http.MethodGet, path, "", cookies...)
		if res.Code != http.StatusOK {
			t.Fatalf("invalid stored progress broke %s: %d", path, res.Code)
		}
	}
}

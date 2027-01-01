package backup

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mirivlad/BackupHub/internal/domain"
	"github.com/mirivlad/BackupHub/internal/scheduler"
)

func TestLocalBackupStoresFinalProgress(t *testing.T) {
	requireIntegrationRestic(t)
	svc := serviceFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	src := privateDir(t)
	if err := os.MkdirAll(filepath.Join(src, "Video"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "Video", "clip.txt"), []byte(strings.Repeat("progress ", 2000)), 0600); err != nil {
		t.Fatal(err)
	}
	entry, err := svc.Create(ctx, CreateSource{Name: "progress local", Kind: "local", Path: src})
	if err != nil {
		t.Fatal(err)
	}
	job := createTestBackupJob(t, svc, ctx, entry, "primary")
	runBackup(t, svc, job.ID)
	runs, err := svc.RecentRuns(ctx)
	if err != nil || len(runs) != 1 || runs[0].Progress == nil {
		t.Fatalf("final progress missing: %+v %v", runs, err)
	}
	progress := runs[0].Progress
	if !progress.Final || progress.Outcome != "completed" || progress.SourceKind != "local" || progress.Transport != "local" {
		t.Fatalf("wrong final progress metadata: %+v", progress)
	}
	if phaseByKey(*progress, "prepare").State != domain.ProgressDone ||
		phaseByKey(*progress, "read").State != domain.ProgressSkipped ||
		phaseByKey(*progress, "restic").State != domain.ProgressDone ||
		phaseByKey(*progress, "verify").State != domain.ProgressDone ||
		phaseByKey(*progress, "publish").State != domain.ProgressDone {
		t.Fatalf("phase sequence incomplete: %+v", progress.Phases)
	}
	restic := phaseByKey(*progress, "restic")
	if restic.Bytes == 0 || restic.Files == 0 || restic.FinishedAt == nil || restic.LastProgressAt == nil {
		t.Fatalf("restic stage counters missing: %+v", restic)
	}
	if progress.NewDataBytes == nil || *progress.NewDataBytes == 0 {
		t.Fatalf("new repository data not distinguished: %+v", progress)
	}
	verify := phaseByKey(*progress, "verify")
	if verify.Bytes == 0 || verify.Files == 0 || verify.TotalFiles == nil || *verify.TotalFiles == 0 {
		t.Fatalf("verification progress missing: %+v", verify)
	}
	raw, _ := json.Marshal(progress)
	if strings.Contains(string(raw), src) {
		t.Fatalf("absolute source path leaked into progress: %s", raw)
	}
	jobs, err := svc.ListJobs(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].Progress != nil {
		t.Fatalf("completed job must not expose stale active progress: %+v %v", jobs, err)
	}
}

func TestFailedLocalResticAttemptPersistsProgressAndDiagnostics(t *testing.T) {
	requireIntegrationRestic(t)
	realRestic, err := exec.LookPath("restic")
	if err != nil {
		t.Skip("restic unavailable")
	}
	bin := privateDir(t)
	wrapper := `#!/bin/sh
case " $* " in
 *" backup --json "*)
  for last; do :; done
  printf '{"message_type":"status","seconds_remaining":10,"files_done":2,"bytes_done":2048,"total_files":10,"total_bytes":10000,"current_files":["%s/dir/inside.txt"]}\n' "$last"
  printf '{"message_type":"status","seconds_remaining":8,"files_done":3,"bytes_done":3072,"total_files":10,"total_bytes":10000,"current_files":["%s/dir/next.txt"]}\n' "$last"
  echo "fixture-child-stderr" >&2
  exit 3
  ;;
esac
exec "` + realRestic + `" "$@"
`
	if err = os.WriteFile(filepath.Join(bin, "restic"), []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	svc := serviceFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	src := privateDir(t)
	if err = os.MkdirAll(filepath.Join(src, "dir"), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(src, "dir", "inside.txt"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	entry, err := svc.Create(ctx, CreateSource{Name: "failed local", Kind: "local", Path: src})
	if err != nil {
		t.Fatal(err)
	}
	job := createTestBackupJob(t, svc, ctx, entry, "primary")
	if err = svc.Manual(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	ran, err := svc.scheduler.RunDue(ctx)
	if !ran || err == nil {
		t.Fatalf("expected failed backup: ran=%v err=%v", ran, err)
	}
	runs, err := svc.RecentRuns(ctx)
	if err != nil || len(runs) != 1 || runs[0].State != domain.JobFailed || runs[0].Progress == nil {
		t.Fatalf("failed run progress missing: %+v %v", runs, err)
	}
	run := runs[0]
	if !run.Progress.Final || run.Progress.Outcome != "failed" {
		t.Fatalf("wrong outcome: %+v", run.Progress)
	}
	restic := phaseByKey(*run.Progress, "restic")
	if restic.State != domain.ProgressFailed || restic.Bytes != 3072 || restic.Files != 3 ||
		restic.TotalBytes == nil || *restic.TotalBytes != 10000 || restic.CurrentPath != "dir/next.txt" ||
		restic.LastProgressAt == nil {
		t.Fatalf("failed restic progress incomplete: %+v", restic)
	}
	for _, want := range []string{"Прогресс Restic (логический): файлов 3, байт 3072", "Последний файл Restic: \"dir/next.txt\"", "Последний прогресс Restic:"} {
		if !strings.Contains(run.FailureDetail, want) {
			t.Fatalf("failure detail missing %q: %s", want, run.FailureDetail)
		}
	}
	if strings.Contains(run.FailureDetail, src) {
		t.Fatalf("absolute source path leaked into failure detail: %s", run.FailureDetail)
	}
}

func TestStagingCopyFailureRecordsLastPathAndCounters(t *testing.T) {
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	var snapshots []domain.BackupProgress
	tracker := newProgressTrackerAt(func(progress domain.BackupProgress) {
		snapshots = append(snapshots, progress)
	}, func() time.Time { return now })
	ctx := progressContext(tracker)
	noteProgressSource(ctx, "sftp", "staging")
	noteReadStart(ctx, "Получение данных SFTP")
	noteCapturePath(ctx, "dir/partial.bin")
	target := filepath.Join(privateDir(t), "partial.bin")
	reader := io.MultiReader(strings.NewReader("12345"), failingReader{err: errors.New("connection reset")})
	err := copyFile(ctx, target, reader, 0600, time.Time{})
	if err == nil {
		t.Fatal("copyFile unexpectedly succeeded")
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("partial staged file was not removed: %v", statErr)
	}
	detailErr := tracker.failure(&scheduler.FileFailure{Path: "dir/partial.bin", Err: err})
	detail := scheduler.AttemptFailureDetail("network_unavailable", detailErr)
	for _, want := range []string{"файлов 0, байт 5", "dir/partial.bin", "Последний прогресс:"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("failure detail missing %q: %s", want, detail)
		}
	}
	tracker.finish(detailErr, false)
	final := snapshots[len(snapshots)-1]
	read := phaseByKey(final, "read")
	if final.Outcome != "failed" || read.State != domain.ProgressFailed || read.Bytes != 5 ||
		read.CurrentPath != "dir/partial.bin" || read.LastProgressAt == nil || final.Transport != "staging" {
		t.Fatalf("failed staging progress incomplete: %+v", final)
	}
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

func TestParallelAttemptsKeepIndependentProgress(t *testing.T) {
	requireIntegrationRestic(t)
	svc := serviceFixture(t)
	ctx := context.Background()
	for _, statement := range []string{
		"INSERT INTO schedule_runs(id,schedule_id,state,started_at,attempt) VALUES('run-a','job-a','capturing','2027-01-01T00:00:00Z',1)",
		"INSERT INTO schedule_runs(id,schedule_id,state,started_at,attempt) VALUES('run-b','job-b','capturing','2027-01-01T00:00:00Z',1)",
	} {
		if _, err := svc.catalog.DB.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	sinkA, sinkB := newProgressSink(svc.catalog.DB, "run-a"), newProgressSink(svc.catalog.DB, "run-b")
	a := newProgressTrackerAt(sinkA.submit, clock)
	b := newProgressTrackerAt(sinkB.submit, clock)
	ctxA, ctxB := progressContext(a), progressContext(b)
	noteProgressSource(ctxA, "smb", "staging")
	noteProgressSource(ctxB, "sftp", "direct")
	noteReadStart(ctxA, "Получение данных SMB")
	noteReadSkipped(ctxB, "direct")
	noteCapturePath(ctxA, "one/file.bin")
	noteCaptureBytes(ctxA, 100)
	notePhaseStart(ctxB, "restic", "Запись в Restic")
	noteResticStatus(ctxB, "/mnt/b", 2, 2000, 10, 10000, []string{"/mnt/b/two.bin"})
	now = now.Add(2 * time.Second)
	noteCaptureBytes(ctxA, 300)
	noteResticStatus(ctxB, "/mnt/b", 4, 4000, 10, 10000, []string{"/mnt/b/four.bin"})
	a.finish(errors.New("failed"), false)
	b.finish(nil, false)
	sinkA.waitFinal(progressFinalWait)
	sinkB.waitFinal(progressFinalWait)
	var rawA, rawB string
	if err := svc.catalog.DB.QueryRow("SELECT progress_json FROM schedule_runs WHERE id='run-a'").Scan(&rawA); err != nil {
		t.Fatal(err)
	}
	if err := svc.catalog.DB.QueryRow("SELECT progress_json FROM schedule_runs WHERE id='run-b'").Scan(&rawB); err != nil {
		t.Fatal(err)
	}
	progressA, progressB := domain.ParseProgress(rawA), domain.ParseProgress(rawB)
	if progressA == nil || progressB == nil || progressA.Outcome != "failed" || progressB.Outcome != "completed" {
		t.Fatalf("parallel progress corrupted: A=%s B=%s", rawA, rawB)
	}
	if phaseByKey(*progressA, "read").Bytes != 400 || phaseByKey(*progressB, "restic").Bytes != 4000 {
		t.Fatalf("parallel attempts shared counters: A=%+v B=%+v", progressA, progressB)
	}
	// A retry is a new attempt row and receives its own progress snapshot.
	if _, err := svc.catalog.DB.ExecContext(ctx, "INSERT INTO schedule_runs(id,schedule_id,state,started_at,attempt) VALUES('run-a2','job-a','queued','2027-01-01T00:05:00Z',2)"); err != nil {
		t.Fatal(err)
	}
	sinkRetry := newProgressSink(svc.catalog.DB, "run-a2")
	retry := newProgressTrackerAt(sinkRetry.submit, clock)
	noteCapturePath(progressContext(retry), "retry/new.bin")
	noteCaptureBytes(progressContext(retry), 7)
	retry.finish(nil, false)
	sinkRetry.waitFinal(progressFinalWait)
	var rawRetry string
	if err := svc.catalog.DB.QueryRow("SELECT progress_json FROM schedule_runs WHERE id='run-a2'").Scan(&rawRetry); err != nil {
		t.Fatal(err)
	}
	if err := svc.catalog.DB.QueryRow("SELECT progress_json FROM schedule_runs WHERE id='run-a'").Scan(&rawA); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rawRetry, "retry/new.bin") || strings.Contains(rawA, "retry/new.bin") {
		t.Fatalf("retry overwrote previous attempt progress: first=%s retry=%s", rawA, rawRetry)
	}
}

func requireLatestFinalProgress(t *testing.T, svc *Service, wantOutcome string) (scheduler.Run, *domain.BackupProgress) {
	t.Helper()
	runs, err := svc.RecentRuns(context.Background())
	if err != nil || len(runs) == 0 {
		t.Fatalf("latest runs unavailable: %+v %v", runs, err)
	}
	run := runs[0]
	if run.Progress == nil || !run.Progress.Final || run.Progress.Outcome != wantOutcome {
		t.Fatalf("latest run progress missing or wrong outcome: %+v", run)
	}
	return run, run.Progress
}

func requireProgressPhase(t *testing.T, progress *domain.BackupProgress, key string, state domain.ProgressState) domain.ProgressPhase {
	t.Helper()
	phase := phaseByKey(*progress, key)
	if phase.State != state {
		t.Fatalf("phase %s state=%s want=%s: %+v", key, phase.State, state, progress.Phases)
	}
	return phase
}

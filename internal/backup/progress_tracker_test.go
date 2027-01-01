package backup

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mirivlad/BackupHub/internal/domain"
	"github.com/mirivlad/BackupHub/internal/scheduler"
)

func progressContext(progress *attemptProgress) context.Context {
	return context.WithValue(context.Background(), attemptProgressKey{}, progress)
}

func phaseByKey(progress domain.BackupProgress, key string) domain.ProgressPhase {
	for _, phase := range progress.Phases {
		if phase.Key == key {
			return phase
		}
	}
	return domain.ProgressPhase{}
}

func TestProgressRateThrottleAndIndeterminateRead(t *testing.T) {
	var snapshots []domain.BackupProgress
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	tracker := newProgressTrackerAt(func(progress domain.BackupProgress) {
		snapshots = append(snapshots, progress)
	}, func() time.Time { return now })
	ctx := progressContext(tracker)
	noteProgressSource(ctx, "sftp", "staging")
	noteReadStart(ctx, "Получение данных SFTP")
	before := len(snapshots)
	for i := 0; i < 5000; i++ {
		noteCapturePath(ctx, "dir/file.bin")
		noteCaptureBytes(ctx, 262144)
	}
	if len(snapshots) != before {
		t.Fatalf("progress hit SQLite inside throttle window: before=%d after=%d", before, len(snapshots))
	}
	now = now.Add(2 * time.Second)
	noteCaptureFile(ctx)
	if len(snapshots) != before+1 {
		t.Fatalf("expected one throttled snapshot, got %d", len(snapshots)-before)
	}
	read := phaseByKey(snapshots[len(snapshots)-1], "read")
	if read.State != domain.ProgressRunning || read.Bytes != 5000*262144 || read.Files != 1 ||
		read.CurrentPath != "dir/file.bin" || read.SpeedBPS <= 0 || read.LastProgressAt == nil {
		t.Fatalf("unexpected read progress: %+v", read)
	}
	if read.TotalBytes != nil || read.Percent != nil || read.ETASeconds != nil {
		t.Fatalf("indeterminate read phase must not invent total/ETA: %+v", read)
	}
	if snapshots[len(snapshots)-1].Transport != "staging" || snapshots[len(snapshots)-1].SourceKind != "sftp" {
		t.Fatalf("transport metadata lost: %+v", snapshots[len(snapshots)-1])
	}
}

func TestProgressResticETARequiresReliableTotalAndStability(t *testing.T) {
	var snapshots []domain.BackupProgress
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	tracker := newProgressTrackerAt(func(progress domain.BackupProgress) {
		snapshots = append(snapshots, progress)
	}, func() time.Time { return now })
	ctx := progressContext(tracker)
	noteProgressSource(ctx, "smb", "direct")
	noteReadSkipped(ctx, "direct")
	notePhaseStart(ctx, "restic", "Запись в Restic")
	root := "/mnt/remote"
	noteResticStatus(ctx, root, 1, 1000, 10, 10000, []string{root + "/one.bin"})
	now = now.Add(2 * time.Second)
	noteResticStatus(ctx, root, 4, 4000, 10, 10000, []string{root + "/four.bin"})
	restic := phaseByKey(snapshots[len(snapshots)-1], "restic")
	if restic.ETASeconds != nil {
		t.Fatalf("ETA appeared before stable total and elapsed thresholds: %+v", restic)
	}
	if restic.Percent == nil || restic.TotalBytes == nil || *restic.TotalBytes != 10000 || restic.SpeedBPS <= 0 {
		t.Fatalf("missing reliable total/percent/speed: %+v", restic)
	}
	now = now.Add(3 * time.Second)
	noteResticStatus(ctx, root, 6, 6000, 10, 10000, []string{root + "/six.bin"})
	restic = phaseByKey(snapshots[len(snapshots)-1], "restic")
	if restic.ETASeconds == nil || *restic.ETASeconds <= 0 {
		t.Fatalf("expected ETA with stable total: %+v", restic)
	}
	// A changed total makes the estimate unreliable until it stays stable.
	now = now.Add(time.Second)
	noteResticStatus(ctx, root, 7, 7000, 15, 20000, []string{root + "/seven.bin"})
	restic = phaseByKey(snapshots[len(snapshots)-1], "restic")
	if restic.ETASeconds != nil || restic.TotalBytes == nil || *restic.TotalBytes != 20000 {
		t.Fatalf("changed total must hide ETA until stable: %+v", restic)
	}
	now = now.Add(4 * time.Second)
	noteResticStatus(ctx, root, 9, 9000, 15, 20000, nil)
	restic = phaseByKey(snapshots[len(snapshots)-1], "restic")
	if restic.ETASeconds == nil || restic.CurrentPath != "seven.bin" {
		t.Fatalf("ETA should return after stable total while preserving last path: %+v", restic)
	}
}

func TestProgressUnknownTotalAndFinalSummary(t *testing.T) {
	var snapshots []domain.BackupProgress
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	tracker := newProgressTrackerAt(func(progress domain.BackupProgress) {
		snapshots = append(snapshots, progress)
	}, func() time.Time { return now })
	ctx := progressContext(tracker)
	noteResticStatus(ctx, "/src", 2, 200, 0, 0, []string{"/src/a", "outside"})
	now = now.Add(2 * time.Second)
	noteResticStatus(ctx, "/src", 4, 400, 0, 0, []string{"/src/b"})
	last := snapshots[len(snapshots)-1]
	restic := phaseByKey(last, "restic")
	if restic.TotalBytes != nil || restic.TotalFiles != nil || restic.Percent != nil || restic.ETASeconds != nil {
		t.Fatalf("unknown total must stay indeterminate: %+v", restic)
	}
	if restic.CurrentPath != "b" || strings.Contains(restic.CurrentPath, "/src") {
		t.Fatalf("path must be source-relative: %q", restic.CurrentPath)
	}
	dataAdded, dataPacked, processed := uint64(123), uint64(100), uint64(400)
	now = now.Add(time.Second)
	noteResticSummary(ctx, resticSummaryData{DataAdded: &dataAdded, DataAddedPacked: &dataPacked, TotalBytesProcessed: &processed})
	last = snapshots[len(snapshots)-1]
	if last.NewDataBytes == nil || *last.NewDataBytes != 123 || last.NewDataPackedBytes == nil || *last.NewDataPackedBytes != 100 {
		t.Fatalf("summary new-data counters lost: %+v", last)
	}
	notePhaseDone(ctx, "restic", "")
	notePhaseStart(ctx, "verify", "Проверка")
	now = now.Add(time.Second)
	noteVerifyTotals(ctx, 10, 1000)
	now = now.Add(time.Second)
	noteVerifyEntry(ctx, 5, 500, "dir/file")
	verify := phaseByKey(snapshots[len(snapshots)-1], "verify")
	if verify.TotalFiles == nil || *verify.TotalFiles != 10 || verify.Percent == nil || *verify.Percent != 0.5 {
		t.Fatalf("verify progress missing: %+v", verify)
	}
	notePhaseDone(ctx, "verify", "")
	notePhaseStart(ctx, "publish", "Сохранение манифеста")
	notePhaseDone(ctx, "publish", "Снимок опубликован")
	tracker.finish(nil, false)
	final := snapshots[len(snapshots)-1]
	if !final.Final || final.Outcome != "completed" || phaseByKey(final, "restic").State != domain.ProgressDone ||
		phaseByKey(final, "verify").State != domain.ProgressDone || phaseByKey(final, "publish").State != domain.ProgressDone {
		t.Fatalf("unexpected final progress: %+v", final)
	}
}

func TestProgressPathsSanitizedAndFailureState(t *testing.T) {
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	var snapshots []domain.BackupProgress
	tracker := newProgressTrackerAt(func(progress domain.BackupProgress) {
		snapshots = append(snapshots, progress)
	}, func() time.Time { return now })
	ctx := progressContext(tracker)
	long := strings.Repeat("я", 5000) + "\nsecret\x00"
	noteCapturePath(ctx, "folder/"+long)
	noteCaptureBytes(ctx, 10)
	noteCaptureFile(ctx)
	if rel := safeResticPath("/stage/tree", "/stage/tree/../outside", ""); rel != "" {
		t.Fatalf("escaped restic path accepted: %q", rel)
	}
	if rel := safeResticPath("/stage/tree", "/stage/tree/sub/файл", ""); rel != "sub/файл" {
		t.Fatalf("relative path lost: %q", rel)
	}
	detailErr := tracker.failure(errors.New("failed"))
	var progressErr *scheduler.AttemptProgressError
	if !errors.As(detailErr, &progressErr) || progressErr.CaptureBytes != 10 || progressErr.CaptureFiles != 1 ||
		progressErr.CapturePath == "" || progressErr.CaptureAt.IsZero() {
		t.Fatalf("failure snapshot lost counters: %+v", progressErr)
	}
	tracker.finish(errors.New("failed"), false)
	final := snapshots[len(snapshots)-1]
	read := phaseByKey(final, "read")
	if !utf8.ValidString(read.CurrentPath) || strings.ContainsAny(read.CurrentPath, "\n\x00") ||
		utf8.RuneCountInString(read.CurrentPath) > progressPathLimit+1 || !strings.HasPrefix(read.CurrentPath, "folder/") ||
		read.Bytes != 10 || read.Files != 1 || read.CurrentPath == "" {
		t.Fatalf("unsafe or incomplete progress stored: %+v", read)
	}
	if !final.Final || final.Outcome != "failed" || read.State != domain.ProgressFailed || read.FinishedAt == nil {
		t.Fatalf("failed phase not finalized: %+v", final)
	}
	ctxCanceled := progressContext(tracker)
	_ = ctxCanceled
}

func TestProgressCancellationKeepsLastCountersAsInterrupted(t *testing.T) {
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	var snapshots []domain.BackupProgress
	tracker := newProgressTrackerAt(func(progress domain.BackupProgress) {
		snapshots = append(snapshots, progress)
	}, func() time.Time { return now })
	ctx := progressContext(tracker)
	noteProgressSource(ctx, "sftp", "staging")
	noteReadStart(ctx, "Получение данных SFTP")
	noteCapturePath(ctx, "dir/cancelled.bin")
	noteCaptureBytes(ctx, 4096)
	noteCaptureFile(ctx)
	now = now.Add(2 * time.Second)
	tracker.finish(fmt.Errorf("stopped: %w", context.Canceled), true)
	final := snapshots[len(snapshots)-1]
	read := phaseByKey(final, "read")
	if !final.Final || final.Outcome != "interrupted" || read.State != domain.ProgressInterrupted ||
		read.Bytes != 4096 || read.Files != 1 || read.CurrentPath != "dir/cancelled.bin" || read.LastProgressAt == nil {
		t.Fatalf("cancelled attempt progress was not preserved: %+v", final)
	}
}

func TestProgressSpeedIsSmoothedOverWindow(t *testing.T) {
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	var snapshots []domain.BackupProgress
	tracker := newProgressTrackerAt(func(progress domain.BackupProgress) {
		snapshots = append(snapshots, progress)
	}, func() time.Time { return now })
	ctx := progressContext(tracker)
	noteProgressSource(ctx, "sftp", "staging")
	noteReadStart(ctx, "Получение данных SFTP")
	noteCaptureBytes(ctx, 2000)
	now = now.Add(2 * time.Second)
	noteCaptureBytes(ctx, 2000) // total 4000 over 2s = 2000 B/s
	first := phaseByKey(snapshots[len(snapshots)-1], "read")
	if first.SpeedBPS < 1900 || first.SpeedBPS > 2100 {
		t.Fatalf("unexpected initial speed: %+v", first)
	}
	now = now.Add(time.Second)
	noteCaptureBytes(ctx, 198000) // burst to 202000; averaged over 3s, not instant
	burst := phaseByKey(snapshots[len(snapshots)-1], "read")
	if burst.SpeedBPS < 60000 || burst.SpeedBPS > 70000 {
		t.Fatalf("burst was not smoothed by sliding window: %+v", burst)
	}
	now = now.Add(11 * time.Second)
	noteCaptureBytes(ctx, 1000) // long stall then small move: old window points expire
	stalled := phaseByKey(snapshots[len(snapshots)-1], "read")
	if stalled.SpeedBPS > 10000 {
		t.Fatalf("stalled window kept stale burst speed: %+v", stalled)
	}
	if stalled.LastProgressAt == nil {
		t.Fatalf("last progress timestamp lost: %+v", stalled)
	}
}

func TestProgressDirectModeFailurePreservesResticDiagnostics(t *testing.T) {
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	var snapshots []domain.BackupProgress
	tracker := newProgressTrackerAt(func(progress domain.BackupProgress) {
		snapshots = append(snapshots, progress)
	}, func() time.Time { return now })
	ctx := progressContext(tracker)
	noteProgressSource(ctx, "smb", "direct")
	noteReadSkipped(ctx, "direct")
	notePhaseStart(ctx, "restic", "Запись в Restic")
	root := "/run/backuphub-remote/mount"
	noteResticStatus(ctx, root, 3, 4096, 10, 10000, []string{root + "/photo/current.jpg"})
	now = now.Add(2 * time.Second)
	noteResticStatus(ctx, root, 5, 8192, 10, 10000, []string{root + "/photo/next.jpg"})
	tracker.finish(errors.New("source read failed"), false)
	failure := tracker.failure(errors.New("source read failed"))
	detail := scheduler.AttemptFailureDetail("network_unavailable", failure)
	for _, want := range []string{"Прогресс Restic (логический): файлов 5, байт 8192", "Последний файл Restic: \"photo/next.jpg\"", "Последний прогресс Restic:"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("direct failure detail missing %q: %s", want, detail)
		}
	}
	if strings.Contains(detail, root) {
		t.Fatalf("direct mount path leaked in failure detail: %s", detail)
	}
	final := snapshots[len(snapshots)-1]
	if final.Transport != "direct" || final.Outcome != "failed" || phaseByKey(final, "read").State != domain.ProgressSkipped {
		t.Fatalf("direct mode progress metadata wrong: %+v", final)
	}
	restic := phaseByKey(final, "restic")
	if restic.State != domain.ProgressFailed || restic.Files != 5 || restic.Bytes != 8192 ||
		restic.CurrentPath != "photo/next.jpg" || restic.LastProgressAt == nil {
		t.Fatalf("direct mode failed restic progress incomplete: %+v", restic)
	}
}

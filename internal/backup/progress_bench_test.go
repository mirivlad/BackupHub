package backup

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mirivlad/BackupHub/internal/domain"
)

// BenchmarkProgressCaptureBlock measures the per-block hot path of staging
// capture (256 KiB buffer) including the mutex, sample window and the
// throttled JSON snapshot callback. SQLite itself is isolated in
// TestProgressRateThrottleAndIndeterminateRead.
func BenchmarkProgressCaptureBlock(b *testing.B) {
	current := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return current }
	persists := 0
	tracker := newProgressTrackerAt(func(progress domain.BackupProgress) {
		persists++
		_, _ = json.Marshal(progress)
	}, clock)
	ctx := progressContext(tracker)
	noteProgressSource(ctx, "sftp", "staging")
	noteReadStart(ctx, "Получение данных SFTP")
	noteCapturePath(ctx, "large/backup-file.bin")
	block := 256 << 10
	b.SetBytes(int64(block))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// A 256 KiB block at about 250 MiB/s advances one millisecond.
		current = current.Add(time.Millisecond)
		noteCaptureBytes(ctx, block)
	}
	b.StopTimer()
	b.ReportMetric(float64(persists), "snapshots")
}

// BenchmarkProgressLargeFileMetadata measures per-file updates during a walk
// over many small files, including 100 ms rate sampling and 1 s persistence.
func BenchmarkProgressLargeFileMetadata(b *testing.B) {
	current := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return current }
	persists := 0
	tracker := newProgressTrackerAt(func(progress domain.BackupProgress) {
		persists++
		_, _ = json.Marshal(progress)
	}, clock)
	ctx := progressContext(tracker)
	noteProgressSource(ctx, "smb", "staging")
	noteReadStart(ctx, "Получение данных SMB")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		current = current.Add(time.Millisecond)
		noteCapturePath(ctx, "many/files/item-000001.bin")
		noteCaptureBytes(ctx, 4096)
		noteCaptureFile(ctx)
	}
	b.StopTimer()
	b.ReportMetric(float64(persists), "snapshots")
}

func TestProgressLargeSimulatedSourceThrottled(t *testing.T) {
	current := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	persists := 0
	tracker := newProgressTrackerAt(func(progress domain.BackupProgress) {
		persists++
	}, func() time.Time { return current })
	ctx := progressContext(tracker)
	noteProgressSource(ctx, "sftp", "staging")
	noteReadStart(ctx, "Получение данных SFTP")
	noteCapturePath(ctx, "large/file.bin")
	base := persists
	const blocks = 200000
	for i := 0; i < blocks; i++ {
		current = current.Add(5 * time.Millisecond) // 1000 seconds, 200k blocks
		noteCaptureBytes(ctx, 256<<10)
	}
	elapsedSeconds := 1000
	if got := persists - base; got > elapsedSeconds+2 {
		t.Fatalf("progress persisted %d times for %d blocks over %ds", got, blocks, elapsedSeconds)
	}
	if got := persists - base; got < 900 {
		t.Fatalf("progress was not persisted while running: %d writes", got)
	}
}

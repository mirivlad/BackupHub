package backup

import (
	"errors"
	"github.com/mirivlad/BackupHub/internal/domain"
	"testing"
	"time"
)

func TestIndependent73StalledResticDropsLiveETA(t *testing.T) {
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	var last domain.BackupProgress
	a := newProgressTrackerAt(func(p domain.BackupProgress) { last = p }, func() time.Time { return now })
	ctx := progressContext(a)
	noteProgressSource(ctx, "sftp", "direct")
	noteReadSkipped(ctx, "direct")
	notePhaseStart(ctx, "restic", "")
	noteResticStatus(ctx, "/source", 1, 1000, 10, 10000, []string{"/source/a"})
	now = now.Add(5 * time.Second)
	noteResticStatus(ctx, "/source", 4, 4000, 10, 10000, []string{"/source/b"})
	p := phaseByKey(last, "restic")
	if p.ETASeconds == nil || p.SpeedBPS <= 0 {
		t.Fatalf("fixture didn't establish ETA: %+v", p)
	}
	now = now.Add(90 * time.Second)
	noteResticStatus(ctx, "/source", 4, 4000, 10, 10000, []string{"/source/b"})
	p = phaseByKey(last, "restic")
	if p.ETASeconds != nil || p.SpeedBPS > 0 {
		t.Fatalf("90s without progress but live rate=%v ETA=%v (snapshot=%s last_progress=%s)", p.SpeedBPS, *p.ETASeconds, last.UpdatedAt, p.LastProgressAt)
	}
}

func TestIndependent73FinalFailureMustNotShowRemainingETA(t *testing.T) {
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	var last domain.BackupProgress
	a := newProgressTrackerAt(func(p domain.BackupProgress) { last = p }, func() time.Time { return now })
	ctx := progressContext(a)
	noteProgressSource(ctx, "sftp", "direct")
	noteReadSkipped(ctx, "direct")
	notePhaseStart(ctx, "restic", "")
	noteResticStatus(ctx, "/source", 1, 1000, 10, 10000, []string{"/source/a"})
	now = now.Add(5 * time.Second)
	noteResticStatus(ctx, "/source", 4, 4000, 10, 10000, []string{"/source/b"})
	a.finish(errors.New("connection lost"), false)
	p := phaseByKey(last, "restic")
	if !last.Final || p.State != domain.ProgressFailed {
		t.Fatal("fixture not finalized")
	}
	if p.ETASeconds != nil {
		t.Fatalf("failed final phase still advertises remaining ETA %ds", *p.ETASeconds)
	}
}

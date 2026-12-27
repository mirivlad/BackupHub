package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const resticStaleLockTimeout = 30 * time.Minute

type resticNotesKey struct{}

type resticNotes struct {
	mu    sync.Mutex
	lines []string
}

func withResticNotes(ctx context.Context) (context.Context, *resticNotes) {
	notes := &resticNotes{}
	return context.WithValue(ctx, resticNotesKey{}, notes), notes
}

func addResticNote(ctx context.Context, format string, args ...any) {
	notes, ok := ctx.Value(resticNotesKey{}).(*resticNotes)
	if !ok {
		return
	}
	line := strings.ToValidUTF8(fmt.Sprintf(format, args...), "?")
	if len(line) > 512 {
		line = line[:512]
	}
	notes.mu.Lock()
	defer notes.mu.Unlock()
	if len(notes.lines) < 32 {
		notes.lines = append(notes.lines, line)
	}
}

func (n *resticNotes) String() string {
	if n == nil {
		return ""
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return strings.Join(n.lines, "\n")
}

type resticLockInfo struct {
	Time      time.Time `json:"time"`
	Exclusive bool      `json:"exclusive"`
	Hostname  string    `json:"hostname"`
	PID       int       `json:"pid"`
}

type resticLockScan struct {
	staleReasons []string
	active       int
	unknown      int
}

func processExists(pid int) (bool, error) {
	if pid <= 0 {
		return false, errors.New("invalid pid")
	}
	err := syscall.Kill(pid, 0)
	switch {
	case err == nil, errors.Is(err, syscall.EPERM):
		return true, nil
	case errors.Is(err, syscall.ESRCH):
		return false, nil
	default:
		return false, err
	}
}

// scanResticLocks classifies lock files without following symlinks. Lock
// files are encrypted by Restic, so they are decoded with standard
// `restic --no-lock cat lock` using the repository's existing access context.
// Only provably stale locks are eligible; an unreadable or malformed lock
// keeps automatic unlock disabled.
func (r *repository) scanResticLocks(ctx context.Context, now time.Time) (resticLockScan, error) {
	var scan resticLockScan
	locksDir := filepath.Join(r.path, "locks")
	entries, err := os.ReadDir(locksDir)
	if errors.Is(err, os.ErrNotExist) {
		return scan, nil
	}
	if err != nil {
		return scan, err
	}
	hostname, hostErr := os.Hostname()
	for _, entry := range entries {
		if entry.IsDir() {
			scan.unknown++
			continue
		}
		path := filepath.Join(locksDir, entry.Name())
		info, err := os.Lstat(path)
		if err != nil {
			scan.unknown++
			continue
		}
		if !info.Mode().IsRegular() {
			scan.unknown++
			continue
		}
		// Restic ignores empty lock files left by interrupted uploads.
		if info.Size() == 0 {
			continue
		}
		if !validResticID(entry.Name()) {
			scan.unknown++
			continue
		}
		cmd := r.command(ctx, nil, "--no-lock", "cat", "lock", entry.Name())
		var stdout, stderr boundedOutput
		stdout.max = 4096
		stderr.max = 512
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err = cmd.Run(); err != nil {
			scan.unknown++
			continue
		}
		var lock resticLockInfo
		if json.Unmarshal(stdout.buf.Bytes(), &lock) != nil || lock.Time.IsZero() {
			scan.unknown++
			continue
		}
		if hostErr == nil && lock.Hostname != "" && lock.Hostname == hostname {
			// Never remove a same-host lock while its process still exists,
			// even if it has not refreshed for a long time.
			alive, aliveErr := processExists(lock.PID)
			if aliveErr != nil {
				scan.unknown++
				continue
			}
			if alive {
				scan.active++
				continue
			}
			scan.staleReasons = append(scan.staleReasons, "процесс Restic на этом узле не запущен")
			continue
		}
		// A lock from another host cannot be checked locally. Restic considers
		// locks stale after 30 minutes without refresh; be equally conservative
		// and never remove a fresh remote lock.
		if now.Sub(lock.Time) > resticStaleLockTimeout {
			scan.staleReasons = append(scan.staleReasons, "блокировка другого узла старше 30 минут")
			continue
		}
		scan.active++
	}
	return scan, nil
}

func (r *repository) unlockStaleLocks(ctx context.Context) (bool, error) {
	scan, err := r.scanResticLocks(ctx, time.Now())
	if err != nil {
		return false, nil
	}
	if len(scan.staleReasons) == 0 || scan.active > 0 || scan.unknown > 0 {
		return false, nil
	}
	// Standard restic unlock without --remove-all. We only call it when every
	// lock is stale by Restic's own rules and no live or unreadable lock exists.
	if _, err = r.runUnlock(ctx); err != nil {
		return false, err
	}
	reason := "устаревшая блокировка Restic"
	if len(scan.staleReasons) > 0 {
		reason = scan.staleReasons[0]
	}
	addResticNote(ctx, "Автоматически снята устаревшая блокировка Restic: %s.", reason)
	return true, nil
}

func (r *repository) runUnlock(ctx context.Context) ([]byte, error) {
	cmd := r.command(ctx, nil, "unlock")
	var stdout, stderr boundedOutput
	stdout.max = 4096
	stderr.max = 2048
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("restic unlock: %w", err)
	}
	return stdout.buf.Bytes(), nil
}

// prepareResticLock clears only provably stale Restic locks before a command.
func (r *repository) prepareResticLock(ctx context.Context) {
	_, _ = r.unlockStaleLocks(ctx)
}

func IsRepositoryLocked(err error) bool {
	return errors.Is(err, errResticRepositoryLocked)
}

func safeResticFailure(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, errResticRepositoryLocked):
		return "Репозиторий заблокирован другим процессом Restic; дождитесь окончания операции или проверьте внешних клиентов."
	case errors.Is(err, errStorageUnavailable):
		return "Хранилище недоступно."
	case errors.Is(err, context.DeadlineExceeded):
		return "Истекло время ожидания операции Restic."
	case errors.Is(err, context.Canceled):
		return "Операция Restic была остановлена."
	default:
		return "Операция Restic завершилась с ошибкой."
	}
}

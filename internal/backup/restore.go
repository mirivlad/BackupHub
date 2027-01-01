package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

var ErrRestoreNameTooLong = errors.New("имя файла или путь в снимке не помещается в локальную файловую систему сервера (NAME_MAX); восстановление отменено без переименования. Безопасная альтернатива: скачайте ZIP из снимка с исходными именами UTF-8 и распакуйте его на совместимую ФС или SMB-ресурс.")

// RestoreToNewDirectory never overwrites an existing file or follows paths
// outside the dedicated server-side restore root. It is deliberately not an
// in-place restore onto a live production source.
func (s *Service) RestoreToNewDirectory(ctx context.Context, id string, selections []string) (destination string, resultErr error) {
	if len(selections) > 64 {
		return "", errors.New("too many selections")
	}
	snap, err := s.Snapshot(ctx, id)
	if err != nil {
		return "", err
	}
	requested := map[string]bool{}
	for _, raw := range selections {
		p, err := cleanRel(raw)
		if err != nil {
			return "", err
		}
		requested[p] = true
	}
	if len(requested) == 0 {
		requested["."] = true
	}
	release, ok := s.tryRepositoryWork(snap.RepositoryID)
	if !ok {
		return "", ErrSnapshotBusy
	}
	defer release()
	// Re-read the catalog row under repositoryWork so retention cannot delete
	// the snapshot between discovery and the Restic read.
	snap, err = s.Snapshot(ctx, id)
	if err != nil {
		return "", err
	}
	runID, err := randomID()
	if err != nil {
		return "", err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	selectionKeys := make([]string, 0, len(requested))
	for key := range requested {
		selectionKeys = append(selectionKeys, key)
	}
	sort.Strings(selectionKeys)
	selectionLabel := strings.Join(selectionKeys, ", ")
	if len(selectionLabel) > 4096 {
		selectionLabel = selectionLabel[:4096]
	}
	jobID, jobName, sourceID, sourceName, repositoryName := s.operationSnapshotLabels(ctx, snap.ID, snap.RepositoryID)
	if sourceID == "" {
		sourceID = snap.SourceID
	}
	if sourceName == "" {
		sourceName = snap.SourceName
	}
	if _, err = s.catalog.DB.ExecContext(ctx, `INSERT INTO restore_runs(id,snapshot_id,source_id,repository_id,trigger,state,created_at,started_at,selection,
		job_id,job_name,source_name,repository_name)
		VALUES(?,?,?,?, 'manual', 'running', ?, ?, ?, ?, ?, ?, ?)`, runID, snap.ID, sourceID, snap.RepositoryID,
		now.UnixMilli(), now.UnixMilli(), selectionLabel, jobID, jobName, sourceName, repositoryName); err != nil {
		return "", err
	}
	ctx, resticNotes := withResticNotes(ctx)
	files, copiedBytes := 0, int64(0)
	destinationPath := ""
	defer func() {
		state := "passed"
		detail := fmt.Sprintf("Восстановлено файлов: %d; байт: %d.", files, copiedBytes)
		if resultErr != nil {
			if ctx.Err() != nil {
				state = "interrupted"
				detail = "Восстановление прервано."
			} else {
				state = "failed"
				detail = restoreFailureDetail(resultErr)
			}
			if destinationPath != "" {
				_ = os.RemoveAll(destinationPath)
			}
		}
		finishCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = s.catalog.DB.ExecContext(finishCtx, `UPDATE restore_runs SET state=?,finished_at=?,files=?,bytes=?,detail=?,notes=?
			WHERE id=?`, state, time.Now().UnixMilli(), files, copiedBytes, safeRetentionDetail(detail),
			safeRetentionDetail(resticNotes.String()), runID)
	}()
	repo, err := s.repositoryFor(ctx, snap.RepositoryID)
	if err != nil {
		return "", err
	}
	entries, err := repo.listTree(ctx, snap.ResticID)
	if err != nil {
		return "", safeRestoreResticError(err)
	}
	root := filepath.Join(s.catalog.DataDir, "restores")
	if err = os.MkdirAll(root, 0700); err != nil {
		return "", errors.New("не удалось подготовить каталог восстановления")
	}
	restoreID, err := randomID()
	if err != nil {
		return "", err
	}
	destinationPath = filepath.Join(root, id+"-"+restoreID)
	if err = os.Mkdir(destinationPath, 0700); err != nil {
		destinationPath = ""
		return "", errors.New("не удалось создать отдельный каталог восстановления")
	}
	success := false
	defer func() {
		if !success && destinationPath != "" {
			_ = os.RemoveAll(destinationPath)
		}
	}()
	for _, entry := range entries {
		if err = ctx.Err(); err != nil {
			return "", err
		}
		physical, err := relativeTo(snap.Root, entry.Path)
		if err != nil {
			continue
		}
		physical = filepath.ToSlash(physical)
		if physical == "." {
			continue
		}
		rel, complete, err := decodeSnapshotRel(snap, physical)
		if err != nil {
			return "", errors.New("некорректный путь восстановления")
		}
		if !complete || rel == "." {
			continue
		}
		include := requested["."]
		for selection := range requested {
			if rel == selection || strings.HasPrefix(rel, selection+"/") {
				include = true
				break
			}
		}
		if !include {
			continue
		}
		if entry.Type != "file" {
			continue
		}
		out, err := safeLocal(destinationPath, rel)
		if err != nil {
			return "", errors.New("некорректный путь восстановления")
		}
		if err = os.MkdirAll(filepath.Dir(out), 0700); err != nil {
			if errors.Is(err, syscall.ENAMETOOLONG) {
				return "", ErrRestoreNameTooLong
			}
			return "", errors.New("не удалось подготовить каталог файла")
		}
		f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			if errors.Is(err, syscall.ENAMETOOLONG) {
				return "", ErrRestoreNameTooLong
			}
			return "", errors.New("не удалось создать файл восстановления")
		}
		dumpErr := repo.dumpFile(ctx, snap.ResticID, entry.Path, f)
		syncErr := f.Sync()
		closeErr := f.Close()
		if dumpErr != nil {
			if errors.Is(dumpErr, errResticRepositoryLocked) {
				return "", errResticRepositoryLocked
			}
			return "", errors.New("не удалось прочитать файл из Restic")
		}
		if syncErr != nil {
			return "", errors.New("не удалось сохранить восстановленный файл")
		}
		if closeErr != nil {
			return "", errors.New("не удалось закрыть восстановленный файл")
		}
		if entry.Mode&0111 != 0 {
			_ = os.Chmod(out, 0600|os.FileMode(entry.Mode&0111))
		}
		if !entry.MTime.IsZero() {
			_ = os.Chtimes(out, entry.MTime, entry.MTime)
		}
		files++
		copiedBytes += int64(entry.Size)
	}
	if files == 0 {
		return "", errors.New("не найдено обычных файлов по выбранному пути")
	}
	note := fmt.Sprintf("BackupHub restore copy created %s UTC from snapshot %s.\nThis is not an in-place restore. Verify data before transferring it to the original source.\n", time.Now().UTC().Format(time.RFC3339), snap.ID)
	readme, err := os.OpenFile(filepath.Join(destinationPath, "BACKUPHUB-RESTORE-README.txt"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return "", errors.New("не удалось записать описание восстановления")
	}
	if err == nil {
		_, writeErr := readme.WriteString(note)
		closeErr := readme.Close()
		if err = errors.Join(writeErr, closeErr); err != nil {
			return "", errors.New("не удалось записать описание восстановления")
		}
	}
	success = true
	destination = destinationPath
	return destination, nil
}

func safeRestoreResticError(err error) error {
	if errors.Is(err, errResticRepositoryLocked) {
		return errResticRepositoryLocked
	}
	return errors.New("не удалось прочитать структуру снимка Restic")
}

func restoreFailureDetail(err error) string {
	switch {
	case errors.Is(err, ErrRestoreNameTooLong):
		return ErrRestoreNameTooLong.Error()
	case errors.Is(err, errResticRepositoryLocked):
		return "Репозиторий заблокирован другим процессом Restic."
	default:
		msg := err.Error()
		if strings.Contains(strings.ToLower(msg), "restic") || strings.ContainsAny(msg, "/\\") {
			return "Операция восстановления завершилась с ошибкой."
		}
		if msg == "" {
			return "Операция восстановления завершилась с ошибкой."
		}
		return safeRetentionDetail(msg)
	}
}

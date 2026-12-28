package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/hirochachacha/go-smb2/v2/x/protocol"
	"github.com/pkg/sftp"
)

var ErrSourceUnavailable = errors.New("source unavailable")
var ErrSourcePermissionDenied = errors.New("source permission denied")
var ErrSSHHostKeyChanged = errors.New("SSH host key changed")

// BackupFailure carries a component-selected code. Only the centrally
// enumerated transient failures spend the retry budget.
type BackupFailure struct {
	Code string
	Err  error
}

func (e *BackupFailure) Error() string { return e.Err.Error() }
func (e *BackupFailure) Unwrap() error { return e.Err }

// FileFailure records an explicitly selected source-relative path, not an
// arbitrary connector error string or credential-bearing URI.
type FileFailure struct {
	Path string
	Err  error
}

func (e *FileFailure) Error() string { return e.Err.Error() }
func (e *FileFailure) Unwrap() error { return e.Err }

// AttemptProgressError is a typed snapshot of observed counters, not a
// statement about how many new bytes were stored in the repository.
type AttemptProgressError struct {
	Err                                                  error
	CaptureFiles, CaptureBytes, ResticFiles, ResticBytes uint64
	CapturePath, ResticPath, Dialect                     string
	CaptureAt, ResticAt                                  time.Time
}

func (e *AttemptProgressError) Error() string { return e.Err.Error() }
func (e *AttemptProgressError) Unwrap() error { return e.Err }
func displayPath(path string) string {
	name := []rune(path)
	if len(name) > 4096 {
		name = append(name[:4096], '…')
	}
	return fmt.Sprintf("%q", string(name))
}

func failureCode(err error) string {
	var failure *BackupFailure
	switch {
	case errors.Is(err, ErrSSHHostKeyChanged):
		return "ssh_host_key_changed"
	case errors.Is(err, ErrSourcePermissionDenied):
		return "source_permission_denied"
	case errors.As(err, &failure):
		return failure.Code
	case errors.Is(err, ErrSourceUnavailable):
		return "source_unavailable"
	case errors.Is(err, context.DeadlineExceeded):
		return "operation_timeout"
	default:
		return "executor_error"
	}
}

func retryable(code string) bool {
	switch code {
	case "mount_failed", "mount_identity", "source_unavailable", "storage_unavailable", "storage_full", "network_unavailable",
		"operation_timeout", "process_restart", "snapshot_catalog_failed", "restic_interrupted", "restic_repository_locked":
		return true
	default:
		return false
	}
}

// FailureDetail is safe to display to all catalog readers. Raw Restic and
// connector diagnostics can contain credentials or sensitive paths.
func FailureDetail(code string) string {
	switch code {
	case "mount_protocol":
		return "Сервер отклонил версию SMB или параметры протокола (errno 95). Проверьте версию SMB в настройках источника."
	case "mount_configuration":
		return "Не удалось подготовить монтирование. Проверьте наличие CIFS/SSHFS и настройки."
	case "mount_path":
		return "Сетевая папка или подкаталог не найдены."
	case "mount_identity":
		return "Монтирование недоступно или не прошло проверку идентичности. Проверьте журнал backuphub-remote."
	case "mount_failed":
		return "Монтирование не удалось. Проверьте сервер, параметры подключения и журнал backuphub-remote."
	case "source_unavailable":
		return "Источник временно недоступен."
	case "storage_unavailable":
		return "Целевое хранилище недоступно."
	case "source_name_too_long":
		return "Имя или путь не помещается на файловой системе. Файл не пропущен. Для SMB проверьте совместимость прямого режима; автоматический повтор не устранит ограничение."
	case "staging_write_failed":
		return "Не удалось записать временную копию на локальном диске. Проверьте права и файловую систему."
	case "storage_full":
		return "Недостаточно места на целевом диске."
	case "network_unavailable":
		return "Соединение с источником прервано."
	case "operation_timeout":
		return "Истекло время ожидания подключения или прогресса операции."
	case "source_permission_denied", "source_authentication_failed", "storage_authentication_failed":
		return "Проверьте учётные данные и права доступа."
	case "ssh_host_key_changed":
		return "Изменился доверенный ключ SSH-сервера."
	case "repository_integrity":
		return "Restic обнаружил нарушение целостности. Требуется проверка репозитория."
	case "restic_repository_locked":
		return "Репозиторий занят другим процессом Restic. BackupHub повторит попытку по расписанию повторов."
	case "process_restart":
		return "Попытка прервана при остановке службы."
	case "restic_interrupted":
		return "Процесс Restic завершился во время попытки."
	case "snapshot_catalog_failed":
		return "Не удалось завершить запись в каталог SQLite."
	case "restic_partial_backup":
		return "Restic прочитал только часть источника."
	case "source_configuration", "storage_configuration":
		return "Проверьте настройки и доступность необходимых программ."
	case "retry_exhausted":
		return "Лимит повторных попыток исчерпан."
	case "":
		return ""
	default:
		return "Не удалось завершить этап резервного копирования."
	}
}

// AttemptFailureDetail preserves typed diagnostics from the actual failure.
// Never store err.Error() or child process stderr: these may include secrets.
func AttemptFailureDetail(code string, err error) string {
	detail := FailureDetail(code)
	if code == "" || err == nil {
		return detail
	}
	var parts []string
	var file *FileFailure
	if errors.As(err, &file) && file.Path != "" {
		parts = append(parts, "Путь источника: "+displayPath(file.Path))
	}
	var progress *AttemptProgressError
	if errors.As(err, &progress) {
		if progress.CapturePath != "" || !progress.CaptureAt.IsZero() {
			parts = append(parts, fmt.Sprintf("Чтение источника: файлов %d, байт %d", progress.CaptureFiles, progress.CaptureBytes))
			if progress.CapturePath != "" {
				parts = append(parts, "Последний файл: "+displayPath(progress.CapturePath))
			}
			if !progress.CaptureAt.IsZero() {
				parts = append(parts, "Последний прогресс: "+progress.CaptureAt.Format(time.RFC3339Nano))
			}
		}
		if progress.ResticPath != "" || !progress.ResticAt.IsZero() {
			parts = append(parts, fmt.Sprintf("Прогресс Restic (логический): файлов %d, байт %d", progress.ResticFiles, progress.ResticBytes))
			if progress.ResticPath != "" {
				parts = append(parts, "Последний файл Restic: "+displayPath(progress.ResticPath))
			}
			if !progress.ResticAt.IsZero() {
				parts = append(parts, "Последний прогресс Restic: "+progress.ResticAt.Format(time.RFC3339Nano))
			}
		}
		if progress.Dialect != "" {
			parts = append(parts, "SMB dialect: "+progress.Dialect)
		}
	}
	var smb *protocol.ResponseError
	if errors.As(err, &smb) {
		parts = append(parts, fmt.Sprintf("SMB NTSTATUS: 0x%08X", smb.Code))
	}
	var status *sftp.StatusError
	if errors.As(err, &status) {
		parts = append(parts, fmt.Sprintf("SFTP status: %d", status.Code))
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		parts = append(parts, fmt.Sprintf("errno: %d (%s)", int(errno), errno.Error()))
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ProcessState != nil {
		parts = append(parts, fmt.Sprintf("exit code: %d", exit.ExitCode()))
	}
	if len(parts) > 0 {
		detail += "\n" + strings.Join(parts, "; ")
	}
	return detail
}

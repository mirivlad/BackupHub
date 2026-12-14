package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mirivlad/BackupHub/internal/scheduler"
	"github.com/pkg/sftp"
)

type SourceAccessCheck struct {
	Status    string `json:"access_status"`
	Hint      string `json:"access_hint"`
	CheckedAt string `json:"access_checked_at"`
}

var ErrSourceCheckBusy = errors.New("source check already running")

// CheckSource uses the saved credentials, never exposes connector diagnostics
// or starts a backup. A failed check is a result, not a failed source creation.
func (s *Service) CheckSource(ctx context.Context, id string) (SourceAccessCheck, error) {
	var result SourceAccessCheck
	if !safeID(id) {
		return result, errors.New("invalid source ID")
	}
	if !s.sourceCheckMu.TryLock() {
		return result, ErrSourceCheckBusy
	}
	defer s.sourceCheckMu.Unlock()
	src, settings, ref, err := s.source(ctx, id)
	if err != nil {
		return result, err
	}
	if src.Kind == recoveredSourceKind {
		return result, errors.New("recovered source has no live connection")
	}
	check, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var secret string
	if ref != "" {
		data, e := s.vault.Get(check, ref)
		if e != nil {
			return result, e
		}
		secret = string(data)
		clear(data)
	}
	result.Status, result.Hint = s.probeSource(check, src, settings, secret, ref)
	secret = ""
	result.CheckedAt = time.Now().UTC().Format(time.RFC3339Nano)
	// A canceled client does not get to overwrite a previously known result.
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	_, err = s.catalog.DB.ExecContext(ctx, `INSERT INTO source_access_checks(source_id,status,hint,checked_at) VALUES(?,?,?,?)
 ON CONFLICT(source_id) DO UPDATE SET status=excluded.status,hint=excluded.hint,checked_at=excluded.checked_at`, id, result.Status, result.Hint, result.CheckedAt)
	return result, err
}

func (s *Service) probeSource(ctx context.Context, src Source, c Settings, secret, ref string) (string, string) {
	var err error
	if mountedMode(c.CaptureMode) {
		// The mount helper deliberately requires a password or an SSH private key.
		if secret == "" {
			return "error", "Для прямого режима нужен пароль или SSH-ключ. Для входа без пароля используйте классический режим."
		}
		lease, e := s.mountRemote(ctx, src, c, secret, ref)
		if e != nil {
			err = e
		} else {
			defer lease.Close()
			if err = lease.Check(); err == nil {
				f, openErr := os.Open(lease.Path())
				err = openErr
				if err == nil {
					_, err = f.Readdirnames(1)
					_ = f.Close()
					if errors.Is(err, io.EOF) {
						err = nil
					}
				}
				if err == nil {
					err = lease.Check()
				}
			}
		}
	} else {
		switch src.Kind {
		case "local":
			state, hint := assessLocalAccess(filepath.Clean(c.Path))
			if state != "ok" {
				return state, hint
			}
			if c.LocalMount != "" {
				err = checkLocalMount(ctx, c)
			}
		case "smb", smb1Kind:
			err = withSMBDirectory(ctx, c, secret, func() error { return probeSMB1(ctx, c, secret) }, func(fsys fs.FS, base string) error {
				f, e := fsys.Open(base)
				if e != nil {
					return e
				}
				defer f.Close()
				dir, ok := f.(fs.ReadDirFile)
				if !ok {
					return errors.New("directory enumeration unsupported")
				}
				_, e = dir.ReadDir(1)
				if errors.Is(e, io.EOF) {
					return nil
				}
				return e
			})
		case "sftp":
			err = s.withSFTPDirectory(ctx, src.ID, c, secret, func(client *sftp.Client, base string) error {
				_, e := client.ReadDirContext(ctx, base)
				return e
			})
		case "postgres", postgres1CKind:
			err = probePostgres(ctx, c, secret, src.Kind == postgres1CKind)
		default:
			return "unsupported", "Для этого типа источника проверка подключения недоступна."
		}
	}
	if err == nil {
		return "ok", "Подключение и базовый доступ проверены. Полнота резервного копирования не проверялась."
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "timeout", "Истекло время ожидания подключения (15 с)."
	}
	if errors.Is(err, scheduler.ErrSSHHostKeyChanged) {
		return "host_key", "Ключ SSH-сервера изменился. Подключение заблокировано."
	}
	if errors.Is(err, scheduler.ErrSourceUnavailable) {
		return "missing", "Источник недоступен или изменилось монтирование."
	}
	if (src.Kind == "smb" || src.Kind == smb1Kind) && (strings.Contains(strings.ToLower(err.Error()), "doesn't support signing") || strings.Contains(strings.ToLower(err.Error()), "anonymous")) {
		return "denied", "Гостевой SMB без обязательного подписывания не поддерживается."
	}
	if strings.Contains(strings.ToLower(err.Error()), "does not exist") {
		return "missing", "Указанный ресурс, каталог, база или необходимая таблица не найдены."
	}
	if strings.Contains(strings.ToLower(err.Error()), "nt_status_wrong_password") {
		return "auth_failed", "Ошибка входа. Проверьте имя пользователя, пароль или SSH-ключ."
	}
	code := sourceFailure(ctx, err).Code

	switch code {
	case "mount_protocol":
		return "error", "Сервер отклонил выбранную версию SMB или параметры протокола."
	case "mount_configuration":
		return "error", "Не удалось подготовить монтирование. Проверьте настройки, CIFS/SSHFS и службу backuphub-remote."
	case "mount_path":
		return "missing", "Сетевая папка или каталог не найдены."
	case "mount_identity":
		return "error", "Не удалось подтвердить безопасное монтирование. Проверьте службу backuphub-remote."
	case "mount_busy":
		return "error", "Источник занят другой операцией монтирования. Повторите проверку позже."
	case "source_authentication_failed":
		return "auth_failed", "Ошибка входа. Проверьте имя пользователя, пароль или SSH-ключ."
	case "source_permission_denied":
		return "denied", "Недостаточно прав для доступа к источнику."
	case "source_unavailable":
		return "missing", "Указанный ресурс, каталог или база не найдены."
	case "network_unavailable":
		return "network", "Сервер недоступен. Проверьте адрес, порт и сеть."
	case "operation_timeout":
		return "timeout", "Истекло время ожидания подключения."
	default:
		return "error", "Не удалось проверить источник. Проверьте параметры, права и наличие клиентских программ."
	}
}

func probeSMB1(ctx context.Context, c Settings, password string) error {
	cmd, secret, _, err := smb1Command(ctx, c, password, "-c", "ls")
	if err != nil {
		return err
	}
	defer secret.Close()
	var stderr boundedOutput
	stderr.max = 8192
	cmd.Stderr = &stderr
	var stdout boundedOutput
	stdout.max = 8192
	cmd.Stdout = &stdout
	if err = cmd.Run(); err != nil {
		return fmt.Errorf("SMB directory check: %w: %s", err, stderr.String())
	}
	// Samba sometimes returns success even with a failed directory command.
	if strings.Contains(strings.ToUpper(stderr.String()), "NT_STATUS_") {
		return errors.New(stderr.String())
	}
	for _, line := range strings.Split(stdout.String(), "\n") {
		if strings.HasPrefix(line, "NT_STATUS_") || (strings.Contains(line, "listing") && strings.Contains(line, "NT_STATUS_")) {
			return errors.New(line)
		}
	}
	return nil
}

func probePostgres(ctx context.Context, c Settings, password string, oneC bool) error {
	host, port := c.Host, "5432"
	if h, p, e := net.SplitHostPort(host); e == nil {
		host, port = h, p
	}
	// Use a fixed read-only SQL statement; no interpolation of settings or secrets.
	query := "SELECT 1"
	if oneC {
		query = "SELECT binarydata FROM public.config LIMIT 0"
	}
	cmd := operationCommand(ctx, nil, "psql", "-X", "-w", "-qAt", "-v", "ON_ERROR_STOP=1", "-c", query)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LANG=C", "PGHOST=" + host, "PGPORT=" + port, "PGUSER=" + c.Username, "PGDATABASE=" + c.Database, "PGPASSWORD=" + password, "PGPASSFILE=/dev/null", "PGCONNECT_TIMEOUT=" + connectSeconds(ctx), "PGOPTIONS=-c default_transaction_read_only=on"}
	var stderr boundedOutput
	stderr.max = 4096
	cmd.Stderr = &stderr
	cmd.Stdout = io.Discard
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("PostgreSQL connection check: %w: %s", err, stderr.String())
	}
	return nil
}

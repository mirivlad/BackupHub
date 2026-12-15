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
	"syscall"
	"testing"
	"time"

	"github.com/hirochachacha/go-smb2/v2/x/protocol"
	"github.com/mirivlad/BackupHub/internal/scheduler"
)

func TestSourceFailureTypedErrors(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"long filename", &fs.PathError{Op: "open", Path: "x", Err: syscall.ENAMETOOLONG}, "source_name_too_long"},
		{"unrelated errno", &fs.PathError{Op: "open", Path: "connection reset", Err: syscall.EINVAL}, "source_configuration"},
		{"disk full", &fs.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}, "storage_full"},
		{"permission", &fs.PathError{Op: "open", Path: "x", Err: syscall.EACCES}, "source_permission_denied"},
		{"reset", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, "network_unavailable"},
		{"refused", syscall.ECONNREFUSED, "network_unavailable"},
		{"timeout", syscall.ETIMEDOUT, "operation_timeout"},
		{"eof", io.ErrUnexpectedEOF, "network_unavailable"},
		{"logon", &protocol.ResponseError{Code: 0xc000006d}, "source_authentication_failed"},
		{"name too long SMB", &protocol.ResponseError{Code: 0xc0000106}, "source_name_too_long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := sourceFailure(ctx, fmt.Errorf("outer: %w", tc.err))
			if e.Code != tc.want {
				t.Fatalf("got %s, want %s", e.Code, tc.want)
			}
		})
	}
}

func TestStagingLongUnicodeNameIsPermanent(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	name := strings.Repeat("я", 127) + ".pdf"
	if len(name) != 258 {
		t.Fatal(len(name))
	}
	err := copyFile(ctx, filepath.Join(root, name), strings.NewReader("test"), 0600, time.Time{})
	if !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatalf("expected real NAME_MAX failure: %v", err)
	}
	err = &scheduler.FileFailure{Path: "nested/" + name, Err: err}
	failure := sourceFailure(ctx, err)
	if failure.Code != "source_name_too_long" {
		t.Fatal(failure.Code)
	}
	detail := scheduler.AttemptFailureDetail(failure.Code, failure)
	if !strings.Contains(detail, name) || !strings.Contains(detail, "errno: 36") || strings.Contains(detail, root) {
		t.Fatal(detail)
	}
	entries, e := os.ReadDir(root)
	if e != nil || len(entries) != 0 {
		t.Fatalf("unexpected output %v %v", entries, e)
	}
}

func TestFailedAttemptProgress(t *testing.T) {
	ctx := context.WithValue(context.Background(), attemptProgressKey{}, &attemptProgress{})
	root := t.TempDir()
	noteCapturePath(ctx, "first")
	if err := copyFile(ctx, filepath.Join(root, "first"), strings.NewReader("hello"), 0600, time.Time{}); err != nil {
		t.Fatal(err)
	}
	noteCaptureFile(ctx)
	noteCapturePath(ctx, "nested/next")
	noteResticProgress(ctx, root, 3, 1024, []string{filepath.Join(root, "first")})
	stats := attemptStats(ctx)
	failure := stats.failure(fmt.Errorf("private text: %w", syscall.EIO))
	detail := scheduler.AttemptFailureDetail("storage_unavailable", failure)
	for _, want := range []string{"файлов 1, байт 5", "nested/next", "файлов 3, байт 1024", "Последний прогресс", "errno: 5"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("missing %s: %s", want, detail)
		}
	}
	if strings.Contains(detail, root) || strings.Contains(detail, "private text") {
		t.Fatal("raw path or error leaked")
	}
}

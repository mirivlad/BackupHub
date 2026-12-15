package scheduler

import (
	"fmt"
	"strings"
	"syscall"
	"testing"
)

func TestAttemptFailureDetailDoesNotExposeRawError(t *testing.T) {
	err := fmt.Errorf("private password=do-not-log: %w", syscall.EACCES)
	detail := AttemptFailureDetail("source_permission_denied", err)
	if !strings.Contains(detail, "errno: 13") || strings.Contains(detail, "do-not-log") {
		t.Fatal(detail)
	}
	if got := AttemptFailureDetail("source_configuration", fmt.Errorf("private credential")); got != FailureDetail("source_configuration") {
		t.Fatal(got)
	}
}

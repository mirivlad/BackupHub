package remotemount

import (
	"context"
	"errors"
	"os"
	"strings"
)

func ValidSMBDialect(v string) bool {
	switch v {
	case "2.0", "2.1", "3.0", "3.02", "3.1.1":
		return true
	}
	return false
}

// The kernel's default negotiates 2.1 and later. SMB2.0 is a separate
// explicitly signed fallback; never retry with SMB1 or weakened security.
func smbAttempts(mode, last string) []string {
	if ValidSMBDialect(mode) {
		return []string{mode}
	}
	out := []string{}
	if ValidSMBDialect(last) {
		out = append(out, last)
	}
	out = append(out, "auto")
	if last != "2.0" {
		out = append(out, "2.0")
	}
	return out
}

// Only expose fixed messages, not untrusted stderr (which may contain secrets).
func classifyMountFailure(ctx context.Context, kind, stderr string, err error) error {
	if ctx.Err() != nil {
		return &MountError{"operation_timeout", "remote mount timed out or canceled"}
	}
	if errors.Is(err, os.ErrNotExist) {
		return &MountError{"mount_configuration", "mount utility is missing"}
	}
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if kind == "smb" && strings.HasPrefix(line, "mount error(95):") {
			return &MountError{"mount_protocol", "SMB mount rejected as unsupported (errno 95)"}
		}
		if strings.HasPrefix(line, "mount error(13):") || strings.Contains(line, "Permission denied") {
			return &MountError{"source_permission_denied", "remote mount authentication or permission denied"}
		}
		if strings.HasPrefix(line, "mount error(2):") {
			return &MountError{"mount_path", "remote share or directory not found"}
		}
		if strings.HasPrefix(line, "mount error(110):") {
			return &MountError{"operation_timeout", "remote mount timed out"}
		}
		if strings.HasPrefix(line, "mount error(111):") || strings.HasPrefix(line, "mount error(113):") || strings.HasPrefix(line, "mount error(101):") {
			return &MountError{"network_unavailable", "remote mount network unavailable"}
		}
	}
	return &MountError{"mount_failed", "remote mount failed; check server, credentials and connector packages"}
}

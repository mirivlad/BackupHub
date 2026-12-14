package backup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

func validateInput(in CreateSource, repo, state, stage string) error {
	if len(in.Password) > 4096 || len(in.PrivateKey) > 65536 || len(in.KeyPassphrase) > 4096 || len(in.Host) > 255 || len(in.Username) > 256 || len(in.Path) > 4096 || len(in.Share) > 255 || len(in.Database) > 256 {
		return errors.New("source setting too long")
	}
	if in.ClearPassword && (in.Password != "" || in.AuthMethod == "key" && in.Kind == "sftp") {
		return errors.New("invalid password clearing request")
	}
	switch in.Kind {
	case "local":
		if !filepath.IsAbs(in.Path) || filepath.Clean(in.Path) == "/" {
			return errors.New("local source must be an absolute non-root directory")
		}
		abs := filepath.Clean(in.Path)
		for _, protected := range []string{repo, state, stage} {
			if protected == "" {
				continue
			}
			p := filepath.Clean(protected)
			if abs == p || strings.HasPrefix(p, abs+string(os.PathSeparator)) || strings.HasPrefix(abs, p+string(os.PathSeparator)) {
				return errors.New("source overlaps BackupHub state/repository")
			}
		}
	case "smb", smb1Kind:
		if in.Host == "" || in.Share == "" || in.Username == "" {
			return errors.New("SMB host/share/username required; unsigned guest sessions are not supported")
		}
		if strings.ContainsAny(in.Host, "/\\@\x00") || strings.ContainsAny(in.Share, "/\\\x00") {
			return errors.New("invalid SMB host or share")
		}
	case "sftp":
		if in.Host == "" || in.Username == "" || !strings.HasPrefix(in.Path, "/") {
			return errors.New("SFTP host, username and absolute path required")
		}
		if strings.ContainsAny(in.Host, "/@\\\x00") {
			return errors.New("invalid SFTP host")
		}
		if in.AuthMethod == "key" {
			if in.PrivateKey == "" {
				return errors.New("SFTP private key is required")
			}
			if _, err := parseSSHKey(in.PrivateKey, in.KeyPassphrase); err != nil {
				return err
			}
		} else if in.AuthMethod != "" && in.AuthMethod != "password" {
			return errors.New("unsupported SSH authentication method")
		}
	case "postgres", postgres1CKind:
		if in.Host == "" || in.Username == "" || in.Database == "" {
			return errors.New("PostgreSQL host/user/database required")
		}
		if strings.ContainsAny(in.Host, "/@\\\x00") || strings.ContainsAny(in.Database, "/\\\x00=") {
			return errors.New("invalid PostgreSQL host/database")
		}
	}
	return nil
}

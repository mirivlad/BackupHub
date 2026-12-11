package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mirivlad/BackupHub/internal/remotemount"
	"github.com/mirivlad/BackupHub/internal/scheduler"
	"golang.org/x/crypto/ssh"
)

const (
	captureStaging          = "staging"
	captureMountFull        = "mount_full"
	captureMountIncremental = "mount_incremental"
	metadataIncremental     = "metadata_incremental"
	defaultFullInterval     = 7
)

func normalizeCapture(in *CreateSource, previous Settings) error {
	if in.Kind != "smb" && in.Kind != "sftp" {
		if in.CaptureMode != "" && in.CaptureMode != captureStaging {
			return errors.New("mount mode is supported only for SMB and SFTP")
		}
		in.CaptureMode = ""
		in.FullIntervalDays = 0
		return nil
	}
	if in.CaptureMode == "" {
		in.CaptureMode = previous.CaptureMode
		if in.CaptureMode == "" {
			in.CaptureMode = captureStaging
		}
		if in.FullIntervalDays == 0 {
			in.FullIntervalDays = previous.FullIntervalDays
		}
	}
	switch in.CaptureMode {
	case captureStaging, captureMountFull:
		in.FullIntervalDays = 0
	case captureMountIncremental:
		if in.FullIntervalDays == 0 {
			in.FullIntervalDays = defaultFullInterval
		}
		if in.FullIntervalDays < 1 || in.FullIntervalDays > 365 {
			return errors.New("full read interval must be 1-365 days")
		}
	default:
		return errors.New("invalid capture mode")
	}
	return nil
}
func mountedMode(mode string) bool {
	return mode == captureMountFull || mode == captureMountIncremental
}

// The path is stable across jobs but changes when the remote location or
// credential reference changes. Mode/refresh changes alone preserve it.
func mountedKey(sourceID string, c Settings, ref string) string {
	raw, _ := json.Marshal([]string{sourceID, c.Host, c.Share, c.Path, c.Username, c.AuthMethod, ref})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func (s *Service) mountRemote(ctx context.Context, source Source, c Settings, secret, ref string) (*remotemount.Lease, error) {
	req := remotemount.Request{Key: mountedKey(source.ID, c, ref), Kind: source.Kind, Host: c.Host, Share: c.Share, Path: c.Path, Username: c.Username, Password: secret}
	if source.Kind == "sftp" {
		req.Share = ""
		// Reuse the already implemented TOFU/pinned host key verification. Do
		// not allow SSHFS to establish independent trust or accept a changed key.
		client, e := s.connectSSH(ctx, source.ID, c, secret)
		if e != nil {
			return nil, e
		}
		_ = client.Close()
		var blob []byte
		if e = s.catalog.DB.QueryRowContext(ctx, "SELECT public_key FROM ssh_trusted_hosts WHERE source_id=?", source.ID).Scan(&blob); e != nil {
			return nil, e
		}
		key, e := ssh.ParsePublicKey(blob)
		if e != nil {
			return nil, e
		}
		req.HostKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
		if c.AuthMethod == "key" {
			var cred sshKeySecret
			if e = json.Unmarshal([]byte(secret), &cred); e != nil {
				return nil, e
			}
			var raw any
			if cred.Passphrase != "" {
				raw, e = ssh.ParseRawPrivateKeyWithPassphrase([]byte(cred.PrivateKey), []byte(cred.Passphrase))
			} else {
				raw, e = ssh.ParseRawPrivateKey([]byte(cred.PrivateKey))
			}
			if e != nil {
				return nil, errors.New("cannot decode stored SSH key for mount")
			}
			block, e := ssh.MarshalPrivateKey(raw, "BackupHub ephemeral mount key")
			if e != nil {
				return nil, errors.New("SSH key type unsupported by SSHFS; use classic mode")
			}
			req.PrivateKey = string(pem.EncodeToMemory(block))
			req.Password = ""
		}
	}
	lease, e := remotemount.Open(ctx, req)
	if e != nil {
		return nil, fmt.Errorf("%w: %v", scheduler.ErrSourceUnavailable, e)
	}
	noteProgress(ctx)
	return lease, nil
}

type mountedRead struct {
	force       bool
	parent      string
	ignoreInode bool
}

func (s *Service) mountedReadOptions(ctx context.Context, sourceID, repoID, root, kind string, c Settings, now time.Time) (mountedRead, error) {
	full := mountedRead{force: true}
	if c.CaptureMode != captureMountIncremental {
		return full, nil
	}
	// Never use a partial/unpublished raw Restic snapshot as a parent.
	// The portable marker and catalog are the authority.
	var lastFull string
	e := s.catalog.DB.QueryRowContext(ctx, `SELECT f.committed_at FROM file_snapshots f JOIN snapshots sp ON sp.id=f.snapshot_id
 WHERE f.source_id=? AND sp.repository_id=? AND sp.state='committed' AND f.root_path=? AND f.consistency='best_effort'
 ORDER BY f.committed_at DESC LIMIT 1`, sourceID, repoID, root).Scan(&lastFull)
	if errors.Is(e, sql.ErrNoRows) {
		return full, nil
	}
	if e != nil {
		return full, e
	}
	at, e := time.Parse(time.RFC3339Nano, lastFull)
	interval := c.FullIntervalDays
	if interval < 1 {
		interval = defaultFullInterval
	}
	if e != nil || at.After(now) || now.Sub(at) >= time.Duration(interval)*24*time.Hour {
		return full, nil
	}
	var parent string
	e = s.catalog.DB.QueryRowContext(ctx, `SELECT f.restic_id FROM file_snapshots f JOIN snapshots sp ON sp.id=f.snapshot_id
 WHERE f.source_id=? AND sp.repository_id=? AND sp.state='committed' AND f.root_path=?
 ORDER BY f.committed_at DESC LIMIT 1`, sourceID, repoID, root).Scan(&parent)
	if errors.Is(e, sql.ErrNoRows) {
		return full, nil
	}
	if e != nil {
		return full, e
	}
	if !validResticID(parent) {
		return full, errors.New("invalid committed parent snapshot")
	}
	return mountedRead{parent: parent, ignoreInode: kind == "sftp"}, nil
}

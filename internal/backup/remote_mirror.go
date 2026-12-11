package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hirochachacha/go-smb2/v2"
	"golang.org/x/sys/unix"
)

const remoteFullInterval = 7 * 24 * time.Hour

var errRemoteTreeChanged = errors.New("remote tree changed during capture")

type mirrorContextKey struct{}
type mirrorState struct {
	FullAt   time.Time
	Digests  map[string]mirrorRecord
	Identity string
}
type remoteStamp struct {
	Size              int64
	Mode              fs.FileMode
	Modified, Changed time.Time
	FileID            uint64
}
type mirrorRecord struct {
	Digest string
	Stamp  remoteStamp
}

func stampRemote(info fs.FileInfo) remoteStamp {
	stamp := remoteStamp{Size: info.Size(), Mode: info.Mode(), Modified: info.ModTime().UTC()}
	if smb, ok := info.Sys().(*smb2.FileStat); ok {
		stamp.Changed = smb.ChangeTime.UTC()
		stamp.FileID = smb.FileId
	}
	return stamp
}
func (a remoteStamp) equal(b remoteStamp) bool {
	return a.Size == b.Size && a.Mode == b.Mode && a.Modified.Equal(b.Modified) &&
		a.Changed.Equal(b.Changed) && a.FileID == b.FileID
}

type remoteMirror struct {
	dir, tree          string
	baseInfo           fs.FileInfo
	lock               *os.File
	previous, next     mirrorState
	observations       map[string]remoteStamp
	full               bool
	downloaded, reused int64
}

func mirrorEnabled(id, kind string) bool {
	if kind != "smb" && kind != "sftp" {
		return false
	}
	for _, selected := range strings.Split(os.Getenv("BACKUPHUB_INCREMENTAL_REMOTE_SOURCES"), ",") {
		if safeID(id) && strings.TrimSpace(selected) == id {
			return true
		}
	}
	return false
}

func openRemoteMirror(ctx context.Context, base, sourceID, kind, ref string, settings Settings) (*remoteMirror, error) {
	if !safeID(sourceID) {
		return nil, errors.New("invalid mirror source ID")
	}
	if err := privateDirectory(base); err != nil {
		return nil, err
	}
	identity, err := json.Marshal([]any{sourceID, kind, ref, settings})
	if err != nil {
		return nil, err
	}
	key := sha256.Sum256(identity)
	parent := filepath.Join(base, "remote-mirror-v1")
	dir := filepath.Join(parent, sourceID+"-"+hex.EncodeToString(key[:]))
	for _, p := range []string{parent, dir} {
		if err = os.Mkdir(p, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if err = privateDirectory(p); err != nil {
			return nil, err
		}
	}
	baseInfo, err := os.Stat(base)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Open(filepath.Join(dir, "lock"), unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	lock := os.NewFile(uintptr(fd), "remote mirror lock")
	if info, e := lock.Stat(); e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		lock.Close()
		return nil, errors.New("invalid mirror lock")
	}
	// The scheduler normally serializes work on the same repository; never
	// allow concurrent mutation even if different jobs share a staging volume.
	if err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("remote mirror busy: %w", err)
	}
	m := &remoteMirror{dir: dir, tree: filepath.Join(dir, "tree"), lock: lock, baseInfo: baseInfo}
	fail := func(err error) (*remoteMirror, error) { m.close(); return nil, err }
	if err = os.Mkdir(m.tree, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return fail(err)
	}
	if err = privateDirectory(m.tree); err != nil {
		return fail(err)
	}
	if err = ctx.Err(); err != nil {
		return fail(err)
	}
	// Missing or damaged cache metadata is a cache miss, never evidence that
	// a remote file is unchanged. The cache is not a backup.
	if info, e := os.Lstat(filepath.Join(dir, "state.json")); e == nil && info.Mode().IsRegular() && info.Mode().Perm()&0077 == 0 {
		if raw, e := os.ReadFile(filepath.Join(dir, "state.json")); e == nil {
			if json.Unmarshal(raw, &m.previous) != nil {
				m.previous = mirrorState{}
			}
		}
	}
	now := time.Now()
	m.full = m.previous.FullAt.IsZero() || m.previous.FullAt.After(now) || now.Sub(m.previous.FullAt) >= remoteFullInterval || m.previous.Digests == nil
	m.next = mirrorState{FullAt: m.previous.FullAt, Digests: map[string]mirrorRecord{}}
	m.observations = map[string]remoteStamp{}
	if m.full {
		m.next.FullAt = now
	}
	return m, nil
}
func (m *remoteMirror) close() { _ = m.lock.Close() }
func (m *remoteMirror) checkBase(base string) error {
	info, err := os.Stat(base)
	if err != nil {
		return err
	}
	if !os.SameFile(m.baseInfo, info) {
		return fmt.Errorf("%w: remote mirror staging volume changed", errStorageUnavailable)
	}
	return nil
}
func sameFileMetadata(a, b fs.FileInfo) bool {
	return a.Mode().IsRegular() && b.Mode().IsRegular() && a.Size() == b.Size() && a.Mode().Perm() == b.Mode().Perm() && a.ModTime().Equal(b.ModTime())
}
func sameRemoteMetadata(a, b fs.FileInfo) bool {
	if !sameFileMetadata(a, b) {
		return false
	}
	x, y := stampRemote(a), stampRemote(b)
	// ReadDir and Stat may supply different optional identity fields. Compare
	// timestamps if supplied by both, not the differing SMB QFid formats.
	if !x.Changed.IsZero() && !y.Changed.IsZero() && !x.Changed.Equal(y.Changed) {
		return false
	}
	return true
}
func (m *remoteMirror) bindIdentity(identity string) {
	m.next.Identity = identity
	if identity != m.previous.Identity {
		m.full = true
		m.next.FullAt = time.Now()
	}
}
func (m *remoteMirror) observe(path string, info fs.FileInfo) error {
	if _, exists := m.observations[path]; exists {
		return errors.New("duplicate remote directory entry")
	}
	m.observations[path] = stampRemote(info)
	return nil
}
func (m *remoteMirror) validateObservation(path string, info fs.FileInfo) error {
	stamp, exists := m.observations[path]
	if !exists || !stamp.equal(stampRemote(info)) {
		return fmt.Errorf("%w: %q", errRemoteTreeChanged, path)
	}
	delete(m.observations, path)
	return nil
}
func (m *remoteMirror) validateComplete() error {
	if len(m.observations) != 0 {
		return fmt.Errorf("%w: remote tree became incomplete", errRemoteTreeChanged)
	}
	return nil
}
func hashMirrorFile(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 256*1024)
	for {
		if err = ctx.Err(); err != nil {
			return "", err
		}
		n, e := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			noteProgress(ctx)
		}
		if errors.Is(e, io.EOF) {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
		if e != nil {
			return "", e
		}
		if n == 0 {
			return "", io.ErrNoProgress
		}
	}
}

// Remote metadata is an optimization hint, not a proof of remote content.
// The digest only validates the local cache. Full mode is the default.
func captureRemoteFile(ctx context.Context, target, relative string, info fs.FileInfo, open func() (io.ReadCloser, error), stat func() (fs.FileInfo, error)) error {
	m, _ := ctx.Value(mirrorContextKey{}).(*remoteMirror)
	if m != nil && !m.full && !info.ModTime().IsZero() {
		if expected := m.previous.Digests[relative]; expected.Digest != "" && expected.Stamp.equal(stampRemote(info)) {
			old, err := safeLocal(m.tree, relative)
			if err != nil {
				return err
			}
			if oldInfo, e := os.Lstat(old); e == nil && sameFileMetadata(oldInfo, info) {
				if actual, e := hashMirrorFile(ctx, old); e == nil && actual == expected.Digest {
					if err = os.Link(old, target); err == nil {
						current, e := stat()
						if e != nil {
							return e
						}
						if !sameRemoteMetadata(info, current) {
							return errRemoteTreeChanged
						}
						m.next.Digests[relative] = expected
						m.reused += info.Size()
						return m.observe(relative, info)
					}
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	src, err := open()
	if err != nil {
		return err
	}
	h := sha256.New()
	var reader io.Reader = src
	if m != nil {
		reader = io.TeeReader(src, h)
	}
	err = copyFile(ctx, target, reader, info.Mode(), info.ModTime())
	if err = errors.Join(err, src.Close()); err != nil {
		return err
	}
	copied, err := os.Stat(target)
	if err != nil {
		return err
	}
	if copied.Size() != info.Size() {
		return errRemoteTreeChanged
	}
	current, err := stat()
	if err != nil {
		return err
	}
	if !sameRemoteMetadata(info, current) {
		return errRemoteTreeChanged
	}
	if m != nil {
		m.next.Digests[relative] = mirrorRecord{Digest: hex.EncodeToString(h.Sum(nil)), Stamp: stampRemote(info)}
		m.downloaded += info.Size()
		return m.observe(relative, info)
	}
	return nil
}

// Exchange only after the complete walk succeeded. An interrupted or failed
// walk never replaces the previous tree; normal staging cleanup owns the old
// generation after exchange. A crash between exchange and state publication
// causes digest mismatches/cache misses, never reuse of unvalidated content.
func (m *remoteMirror) promote(ctx context.Context, root, base string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.checkBase(base); err != nil {
		return err
	}
	if len(m.next.Digests) == 0 {
		// SMB1 fallback uses the full tar connector, not metadata-based reuse.
		return errors.New("remote mirror cannot promote a capture without file digests")
	}
	raw, err := json.Marshal(m.next)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(m.dir, ".state-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err = unix.Renameat2(unix.AT_FDCWD, root, unix.AT_FDCWD, m.tree, unix.RENAME_EXCHANGE); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(m.dir, "state.json")); err != nil {
		return err
	}
	dir, err := os.Open(m.dir)
	if err != nil {
		return err
	}
	if err = errors.Join(dir.Sync(), dir.Close()); err != nil {
		return err
	}
	slog.InfoContext(ctx, "remote incremental capture", "full", m.full, "downloaded_bytes", m.downloaded, "reused_bytes", m.reused)
	return nil
}

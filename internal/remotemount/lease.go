// Package remotemount implements an opt-in, read-only mount lease. The
// unprivileged backup daemon never obtains CAP_SYS_ADMIN or a root shell.
package remotemount

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

const Socket = "/run/backuphub-remote.sock"
const Root = "/run/backuphub-remote"

type Request struct {
	Key, Kind, Host, Share, Path, Username, Password, PrivateKey, HostKey string
	SMBDialect, LastSMBDialect                                            string
}
type response struct{ Error, Code string }
type MountError struct{ Code, Message string }

func (e *MountError) Error() string { return e.Message }

type Identity struct{ ID, Device, Root, Source, FS, Options, Dialect string }

func validKey(key string) bool {
	if len(key) != 64 {
		return false
	}
	for _, c := range key {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
func Target(key string) string { return filepath.Join(Root, key) }

func decodePath(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\").Replace(s)
}
func readIdentity(data, target, kind string) (Identity, error) {
	var result Identity
	for _, line := range strings.Split(data, "\n") {
		halves := strings.SplitN(line, " - ", 2)
		if len(halves) != 2 {
			continue
		}
		left, right := strings.Fields(halves[0]), strings.Fields(halves[1])
		if len(left) < 6 || len(right) < 3 || decodePath(left[4]) != target {
			continue
		}
		if result.ID != "" {
			return Identity{}, errors.New("ambiguous stacked source mounts")
		}
		result = Identity{ID: left[0], Device: left[2], Root: decodePath(left[3]), Source: decodePath(right[1]), FS: right[0], Options: left[5]}
		if result.FS == "cifs" {
			for _, opt := range strings.Split(right[2], ",") {
				if v, ok := strings.CutPrefix(opt, "vers="); ok && ValidSMBDialect(v) {
					result.Dialect = v
				}
			}
		}
	}
	fs := "cifs"
	if kind == "sftp" {
		fs = "fuse.sshfs"
	}
	if result.ID == "" || result.FS != fs {
		return Identity{}, errors.New("expected remote mount is absent")
	}
	for _, opt := range []string{"ro", "nosuid", "nodev", "noexec"} {
		if !strings.Contains(","+result.Options+",", ","+opt+",") {
			return Identity{}, errors.New("unsafe remote mount options")
		}
	}
	return result, nil
}
func Current(target, kind string) (Identity, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return Identity{}, err
	}
	return readIdentity(string(data), target, kind)
}

type Lease struct {
	conn       net.Conn
	root, kind string
	identity   Identity
	lost       atomic.Bool
	done       chan struct{}
	cancel     func() bool
}

func Open(ctx context.Context, req Request) (*Lease, error) {
	if !validKey(req.Key) {
		return nil, errors.New("invalid remote mount key")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", Socket)
	if err != nil {
		return nil, fmt.Errorf("remote mount helper unavailable: %w", err)
	}
	l := &Lease{conn: conn, root: Target(req.Key), kind: req.Kind, done: make(chan struct{})}
	l.cancel = context.AfterFunc(ctx, func() { _ = conn.Close() })
	ok := false
	defer func() {
		if !ok {
			l.cancel()
			_ = conn.Close()
		}
	}()
	_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	if err = json.NewEncoder(conn).Encode(req); err != nil {
		return nil, err
	}
	var res response
	if err = json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&res); err != nil {
		return nil, err
	}
	if res.Error != "" {
		if res.Code != "" {
			return nil, &MountError{Code: res.Code, Message: res.Error}
		}
		return nil, errors.New(res.Error)
	}
	_ = conn.SetDeadline(time.Time{})
	// Host mounts must propagate into the daemon namespace. Never back up an
	// ordinary empty directory when propagation is absent or delayed.
	deadline := time.Now().Add(2 * time.Second)
	for {
		l.identity, err = Current(l.root, l.kind)
		if err == nil {
			expected, e := expectedDevice(req)
			if e != nil || l.identity.Source != expected {
				return nil, errors.New("visible mount differs from requested remote path")
			}
			break
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	go func() { defer close(l.done); var b [1]byte; _, _ = conn.Read(b[:]); l.lost.Store(true) }()
	ok = true
	return l, nil
}
func (l *Lease) Path() string       { return l.root }
func (l *Lease) SMBDialect() string { return l.identity.Dialect }
func (l *Lease) Check() error {
	if l.lost.Load() {
		return errors.New("remote mount lease lost")
	}
	current, err := Current(l.root, l.kind)
	if err != nil {
		return err
	}
	if current != l.identity {
		return errors.New("remote mount identity changed")
	}
	return nil
}
func (l *Lease) Close() {
	l.cancel()
	// The helper closes the connection only after unmounting and releasing
	// its active-source lock. Wait briefly so an immediate retry can remount.
	_ = l.conn.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = l.conn.Write([]byte{0})
	<-l.done
	_ = l.conn.Close()
}

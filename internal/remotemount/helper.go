package remotemount

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

func endpoint(raw, defaultPort string) (string, string, error) {
	host, port, err := net.SplitHostPort(raw)
	if err != nil {
		host, port = raw, defaultPort
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	n, e := strconv.Atoi(port)
	if n < 1 || n > 65535 || e != nil || host == "" || strings.HasPrefix(host, "-") {
		return "", "", errors.New("invalid remote endpoint")
	}
	if net.ParseIP(host) == nil {
		for _, c := range host {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_') {
				return "", "", errors.New("invalid remote host")
			}
		}
	}
	return host, strconv.Itoa(n), nil
}
func cleanSMBPath(raw string) (string, error) {
	p := strings.Trim(strings.ReplaceAll(raw, "\\", "/"), "/")
	if p == "" || p == "." {
		return "", nil
	}
	if !fs.ValidPath(p) || strings.ContainsAny(p, ",\r\n\x00") {
		return "", errors.New("SMB directory is unsupported by mount; use classic mode")
	}
	return p, nil
}
func validText(s string, max int) bool {
	return len(s) > 0 && len(s) <= max && !strings.ContainsAny(s, "\x00\r\n")
}
func validate(r Request) error {
	if !validKey(r.Key) || !validText(r.Host, 255) || !validText(r.Username, 256) || len(r.Path) > 4096 || strings.ContainsAny(r.Path, "\x00\r\n") {
		return errors.New("invalid remote mount request")
	}
	switch r.Kind {
	case "smb":
		if r.SMBDialect != "" && r.SMBDialect != "auto" && !ValidSMBDialect(r.SMBDialect) || r.LastSMBDialect != "" && !ValidSMBDialect(r.LastSMBDialect) {
			return errors.New("invalid SMB dialect")
		}
		if _, _, e := endpoint(r.Host, "445"); e != nil {
			return e
		}
		if !validText(r.Share, 255) || r.Share == "." || r.Share == ".." || strings.ContainsAny(r.Share, "/\\,") || !validText(r.Password, 4096) || r.PrivateKey != "" || r.HostKey != "" {
			return errors.New("unsupported SMB mount credentials or share; use classic mode")
		}
		if strings.ContainsAny(r.Username, "=") {
			return errors.New("unsupported SMB user")
		}
		_, e := cleanSMBPath(r.Path)
		return e
	case "sftp":
		if r.SMBDialect != "" || r.LastSMBDialect != "" {
			return errors.New("SMB dialect is not applicable to SFTP")
		}
		if _, _, e := endpoint(r.Host, "22"); e != nil {
			return e
		}
		if !strings.HasPrefix(r.Path, "/") || filepath.Clean(r.Path) == "/" || strings.HasPrefix(r.Username, "-") {
			return errors.New("unsupported SFTP mount path or user")
		}
		for _, c := range r.Username {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_') {
				return errors.New("unsupported SFTP mount user; use classic mode")
			}
		}
		if !validText(r.HostKey, 16384) || r.Share != "" {
			return errors.New("missing pinned SSH host key")
		}
		if _, _, _, rest, e := ssh.ParseAuthorizedKey([]byte(r.HostKey)); e != nil || len(strings.TrimSpace(string(rest))) != 0 {
			return errors.New("invalid pinned SSH host key")
		}
		if r.PrivateKey != "" {
			if r.Password != "" || len(r.PrivateKey) > 65536 {
				return errors.New("invalid SSH credentials")
			}
			if _, e := ssh.ParsePrivateKey([]byte(r.PrivateKey)); e != nil {
				return errors.New("invalid SSH private key")
			}
		} else if !validText(r.Password, 4096) {
			return errors.New("unsupported SSH password; use classic mode")
		}
	default:
		return errors.New("unsupported remote mount type")
	}
	return nil
}

func anyMount(target string) bool {
	data, e := os.ReadFile("/proc/self/mountinfo")
	if e != nil {
		return true
	} // fail closed
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(strings.SplitN(line, " - ", 2)[0])
		if len(f) > 4 && decodePath(f[4]) == target {
			return true
		}
	}
	return false
}
func detach(target string) error {
	if !anyMount(target) {
		return nil
	}
	if e := unix.Unmount(target, unix.MNT_DETACH); e != nil && !errors.Is(e, unix.EINVAL) {
		return e
	}
	if anyMount(target) {
		return errors.New("remote mount still present")
	}
	return nil
}

// Only directories in a root-owned runtime directory may be mounted or removed.
func checkBase(gid string) error {
	st, e := os.Lstat(Root)
	if e != nil {
		return e
	}
	if !st.IsDir() || st.Mode().Perm() != 0710 {
		return errors.New("unsafe remote mount runtime directory")
	}
	var raw unix.Stat_t
	if e = unix.Lstat(Root, &raw); e != nil || raw.Uid != 0 || strconv.FormatUint(uint64(raw.Gid), 10) != gid {
		return errors.New("remote mount runtime directory must be owned by root:backuphub")
	}
	return nil
}
func createTarget(target string) error {
	if e := os.Mkdir(target, 0700); e != nil && !errors.Is(e, os.ErrExist) {
		return e
	}
	if anyMount(target) {
		return errors.New("remote source mount already exists")
	}
	st, e := os.Lstat(target)
	if e != nil {
		return e
	}
	var raw unix.Stat_t
	if !st.IsDir() || st.Mode().Perm() != 0700 || unix.Lstat(target, &raw) != nil || raw.Uid != 0 {
		return errors.New("unsafe remote mount target")
	}
	entries, e := os.ReadDir(target)
	if e != nil || len(entries) != 0 {
		return errors.New("remote mount target must be empty")
	}
	return nil
}
func expectedDevice(r Request) (string, error) {
	host, _, e := endpoint(r.Host, map[string]string{"smb": "445", "sftp": "22"}[r.Kind])
	if e != nil {
		return "", e
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if r.Kind == "smb" {
		p, e := cleanSMBPath(r.Path)
		if e != nil {
			return "", e
		}
		device := "//" + host + "/" + r.Share
		if p != "" {
			device += "/" + p
		}
		return device, nil
	}
	return r.Username + "@" + host + ":" + filepath.Clean(r.Path), nil
}
func mountCommand(ctx context.Context, r Request, target, uid, gid, secretDir string) (*exec.Cmd, error) {
	host, port, e := endpoint(r.Host, map[string]string{"smb": "445", "sftp": "22"}[r.Kind])
	if e != nil {
		return nil, e
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if r.Kind == "smb" {
		username, domain := r.Username, ""
		if d, u, ok := strings.Cut(username, "\\"); ok {
			domain, username = d, u
		}
		cred := "username=" + username + "\npassword=" + r.Password + "\n"
		if domain != "" {
			cred += "domain=" + domain + "\n"
		}
		name := filepath.Join(secretDir, "credentials")
		if e = os.WriteFile(name, []byte(cred), 0600); e != nil {
			return nil, e
		}
		vers := r.SMBDialect
		if vers == "" || vers == "auto" {
			vers = "default"
		}
		opts := "ro,nosuid,nodev,noexec,vers=" + vers + ",iocharset=utf8,sec=ntlmsspi,cache=none,actimeo=0,nolease,nohandlecache,serverino,soft,nosharesock,uid=" + uid + ",gid=" + gid + ",forceuid,forcegid,file_mode=0400,dir_mode=0500,port=" + port + ",credentials=" + name
		p, e := cleanSMBPath(r.Path)
		if e != nil {
			return nil, e
		}
		// mount.cifs parses the subdirectory from the UNC device. Passing
		// prefixpath separately can silently mount the entire share instead.
		device := "//" + host + "/" + r.Share
		if p != "" {
			device += "/" + p
		}
		return exec.CommandContext(ctx, "/usr/sbin/mount.cifs", device, target, "-o", opts), nil
	}
	known := filepath.Join(secretDir, "known_hosts")
	if e = os.WriteFile(known, []byte("backuphub-source "+r.HostKey+"\n"), 0600); e != nil {
		return nil, e
	}
	opts := "ro,nosuid,nodev,noexec,allow_other,default_permissions,uid=" + uid + ",gid=" + gid + ",dir_cache=no,attr_timeout=0,entry_timeout=0,negative_timeout=0,ServerAliveInterval=5,ServerAliveCountMax=2,ConnectTimeout=15,StrictHostKeyChecking=yes,HostKeyAlias=backuphub-source,GlobalKnownHostsFile=/dev/null,UserKnownHostsFile=" + known + ",IdentityAgent=none,IdentitiesOnly=yes,NumberOfPasswordPrompts=1"
	var stdin io.Reader
	if r.PrivateKey != "" {
		key := filepath.Join(secretDir, "key")
		if e = os.WriteFile(key, []byte(r.PrivateKey), 0600); e != nil {
			return nil, e
		}
		opts += ",IdentityFile=" + key + ",BatchMode=yes,PreferredAuthentications=publickey"
	} else {
		opts += ",password_stdin,PreferredAuthentications=password,PubkeyAuthentication=no"
		stdin = strings.NewReader(r.Password + "\n")
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/sshfs", "-F", "/dev/null", "-p", port, r.Username+"@"+host+":"+filepath.Clean(r.Path), target, "-o", opts)
	cmd.Stdin = stdin
	return cmd, nil
}

type helper struct {
	mu       sync.Mutex
	active   map[string]bool
	uid, gid string
}

func (h *helper) serveConn(ctx context.Context, c *net.UnixConn) {
	defer c.Close()
	raw, e := c.SyscallConn()
	if e != nil {
		return
	}
	var peer *unix.Ucred
	_ = raw.Control(func(fd uintptr) { peer, _ = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) })
	if peer == nil || strconv.FormatUint(uint64(peer.Uid), 10) != h.uid {
		return
	}
	send := func(e error) error {
		res := response{}
		if e != nil {
			res.Error = e.Error()
			var me *MountError
			if errors.As(e, &me) {
				res.Code = me.Code
			}
			slog.Warn("remote mount request failed", "reason", res.Error)
		}
		return json.NewEncoder(c).Encode(res)
	}
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	var req Request
	dec := json.NewDecoder(io.LimitReader(c, 128<<10))
	dec.DisallowUnknownFields()
	if e = dec.Decode(&req); e != nil {
		_ = send(errors.New("invalid mount request"))
		return
	}
	if e = validate(req); e != nil {
		_ = send(e)
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	h.mu.Lock()
	if h.active[req.Key] {
		h.mu.Unlock()
		_ = send(errors.New("remote source mount busy"))
		return
	}
	h.active[req.Key] = true
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(h.active, req.Key); h.mu.Unlock() }()
	target := Target(req.Key)
	if e = createTarget(target); e != nil {
		_ = send(e)
		return
	}
	defer func() {
		if e := detach(target); e == nil {
			_ = os.Remove(target)
		} else {
			slog.Error("remote mount cleanup failed", "target", target, "error", e)
		}
	}()
	secretDir, e := os.MkdirTemp(Root, ".secret-")
	if e != nil {
		_ = send(errors.New("cannot create mount credentials"))
		return
	}
	defer os.RemoveAll(secretDir) // only our root-owned, never-mounted random secret directory
	leaseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { var b [1]byte; _, _ = c.Read(b[:]); cancel() }()
	mountCtx, stop := context.WithTimeout(leaseCtx, 45*time.Second)
	defer stop()
	versions := []string{""}
	if req.Kind == "smb" {
		versions = smbAttempts(req.SMBDialect, req.LastSMBDialect)
	}
	for i, vers := range versions {
		attempt := req
		attempt.SMBDialect = vers
		if req.Kind == "smb" {
			slog.Info("SMB mount attempt", "source_key", req.Key, "version", vers)
		}
		cmd, buildErr := mountCommand(mountCtx, attempt, target, h.uid, h.gid, secretDir)
		if buildErr != nil {
			e = &MountError{"mount_configuration", "cannot prepare remote mount"}
			break
		}
		stderr, stderrErr := os.CreateTemp(secretDir, "mount-stderr-")
		if stderrErr != nil {
			e = &MountError{"mount_configuration", "cannot prepare private diagnostic file"}
			break
		}
		cmd.Stderr = stderr
		cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "LANG=C.UTF-8", "LC_ALL=C.UTF-8"}
		cmd.WaitDelay = 3 * time.Second
		e = cmd.Run()
		// Use a private file rather than a pipe so a daemonized SSHFS child
		// cannot delay Cmd.Wait by inheriting stderr. Never expose raw output.
		_, _ = stderr.Seek(0, io.SeekStart)
		diagnostic, _ := io.ReadAll(io.LimitReader(stderr, 16384))
		_ = stderr.Close()
		_ = os.Remove(stderr.Name())
		if e == nil {
			break
		}
		e = classifyMountFailure(mountCtx, req.Kind, string(diagnostic), e)
		var me *MountError
		if !errors.As(e, &me) || me.Code != "mount_protocol" || i+1 == len(versions) || mountCtx.Err() != nil {
			break
		}
		if anyMount(target) {
			e = &MountError{"mount_identity", "failed attempt left a mount; refusing fallback"}
			break
		}
		slog.Info("SMB dialect unsupported; trying next version", "source_key", req.Key, "version", vers, "next", versions[i+1])
	}
	if e != nil {
		_ = send(e)
		return
	}
	identity, e := Current(target, req.Kind)
	if e != nil {
		_ = send(e)
		return
	}
	expected, e := expectedDevice(req)
	if e != nil || identity.Source != expected {
		_ = send(errors.New("mounted source differs from requested remote path"))
		return
	}
	if req.Kind == "smb" {
		if ValidSMBDialect(req.SMBDialect) && identity.Dialect != req.SMBDialect {
			_ = send(&MountError{"mount_identity", "mounted SMB version differs from fixed version"})
			return
		}
		slog.Info("SMB mount established", "source_key", req.Key, "version", identity.Dialect)
	}
	// No reconnect option: authentication material is no longer needed.
	if e = os.RemoveAll(secretDir); e != nil {
		_ = send(errors.New("cannot clear temporary mount credentials"))
		return
	}
	if e = send(nil); e != nil {
		return
	}
	<-leaseCtx.Done()
}
func ServeActivated(ctx context.Context) error {
	if os.Geteuid() != 0 || os.Getenv("LISTEN_FDS") != "1" || os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) {
		return errors.New("remote mount helper requires root systemd socket activation")
	}
	acct, e := user.Lookup("backuphub")
	if e != nil {
		return e
	}
	if e = checkBase(acct.Gid); e != nil {
		return e
	}
	// Reap stale owned mounts after a helper crash. Never recurse into a mount.
	entries, e := os.ReadDir(Root)
	if e != nil {
		return e
	}
	for _, entry := range entries {
		name := entry.Name()
		p := filepath.Join(Root, name)
		if validKey(name) && entry.IsDir() {
			if anyMount(p) {
				if _, e1 := Current(p, "smb"); e1 != nil {
					if _, e2 := Current(p, "sftp"); e2 != nil {
						return errors.New("unexpected stale mount in runtime directory")
					}
				}
				if e = detach(p); e != nil {
					return e
				}
			}
			if e = os.Remove(p); e != nil {
				return e
			}
		} else if strings.HasPrefix(name, ".secret-") && entry.IsDir() && !anyMount(p) {
			if e = os.RemoveAll(p); e != nil {
				return e
			}
		}
	}
	f := os.NewFile(3, "remote-mount-socket")
	listener, e := net.FileListener(f)
	_ = f.Close()
	if e != nil {
		return e
	}
	l, ok := listener.(*net.UnixListener)
	if !ok {
		listener.Close()
		return errors.New("remote mount helper requires Unix socket")
	}
	defer l.Close()
	h := &helper{active: map[string]bool{}, uid: acct.Uid, gid: acct.Gid}
	var wg sync.WaitGroup
	go func() { <-ctx.Done(); _ = l.Close() }()
	for {
		c, e := l.AcceptUnix()
		if e != nil {
			if ctx.Err() != nil {
				wg.Wait()
				return nil
			}
			return fmt.Errorf("remote mount accept: %w", e)
		}
		wg.Go(func() { h.serveConn(ctx, c) })
	}
}

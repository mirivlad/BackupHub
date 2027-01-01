package backup

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"github.com/mirivlad/BackupHub/internal/scheduler"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const smb1Kind = "smb1"

var (
	smb1TarCount = regexp.MustCompile(`^tar: dumped ([0-9]+) files and [0-9]+ directories$`)
	smb1TarBytes = regexp.MustCompile(`^Total bytes written: ([0-9]+) \([0-9.]+ [A-Za-z]+/s\)$`)
)

func smb1Command(ctx context.Context, settings Settings, password string, operation ...string) (*exec.Cmd, *os.File, string, error) {
	binary, err := exec.LookPath("smbclient")
	if err != nil {
		return nil, nil, "", errors.New("SMB1 requires the Samba smbclient package")
	}
	setpriv, err := exec.LookPath("setpriv")
	if err != nil {
		return nil, nil, "", errors.New("SMB1 requires setpriv to run the legacy client without daemon capabilities")
	}
	domain, user, err := splitSMBUsername(settings.Username)
	if err != nil {
		return nil, nil, "", err
	}
	if strings.ContainsAny(settings.Username, "%\x00\r\n") || strings.ContainsAny(password, "\x00\r\n") {
		return nil, nil, "", errors.New("invalid SMB1 username or password")
	}
	remote := strings.Trim(strings.ReplaceAll(settings.Path, "\\", "/"), "/")
	if remote != "" && !fs.ValidPath(remote) {
		return nil, nil, "", errors.New("invalid SMB1 share-relative directory")
	}
	host, port := settings.Host, "445"
	if parsedHost, parsedPort, splitErr := net.SplitHostPort(host); splitErr == nil {
		host, port = parsedHost, parsedPort
	}
	secret, err := secretFile(password + "\n")
	if err != nil {
		return nil, nil, "", fmt.Errorf("prepare SMB1 credentials: %w", err)
	}
	args := []string{"--no-new-privs", "--ambient-caps=-all", "--inh-caps=-all", "--", binary,
		"-s", "/dev/null", "-d", "0", "-t", connectSeconds(ctx), "-E", "-p", port, "-m", "NT1", "--option=client min protocol=NT1",
		"--use-kerberos=off", "--client-protection=sign", "--user=" + user, "//" + host + "/" + settings.Share}
	if domain != "" {
		args = append(args, "--workgroup="+domain)
	}
	if remote != "" {
		args = append(args, "-D", remote)
	}
	cmd := operationCommand(ctx, []*os.File{secret}, setpriv, append(args, operation...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LANG=C.UTF-8", "LC_ALL=C.UTF-8", "PASSWD_FILE=/proc/self/fd/3"}
	return cmd, secret, remote, nil
}

func captureSMB1(ctx context.Context, settings Settings, password, target string) error {
	_, err := captureSMB1Encoding(ctx, settings, password, target)
	return err
}

func captureSMB1Encoding(ctx context.Context, settings Settings, password, target string) (bool, error) {
	cmd, secret, remote, err := smb1Command(ctx, settings, password, "-Tc", "-")
	if err != nil {
		return false, err
	}
	defer secret.Close()
	var stderr boundedOutput
	stderr.max = 8192
	cmd.Stderr = &stderr
	stream, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	if err = cmd.Start(); err != nil {
		return false, err
	}
	count, size, used, unpackErr := unpackSMB1TarEncoding(ctx, progressReader{ctx, stream}, remote, target)
	if unpackErr == nil {
		_, unpackErr = io.Copy(io.Discard, stream)
	}
	if unpackErr != nil {
		_ = cmd.Process.Kill()
	}
	if err = cmd.Wait(); err != nil {
		return false, fmt.Errorf("SMB1 capture failed: %w (%s)", errors.Join(unpackErr, err), stderr.String())
	}
	if unpackErr != nil {
		return false, unpackErr
	}
	if err = validateSMB1Summary(stderr.String(), count, size); err != nil {
		return false, err
	}
	return used, nil
}

func unpackSMB1Tar(ctx context.Context, stream io.Reader, remote, target string) (int64, int64, error) {
	count, size, _, err := unpackSMB1TarEncoding(ctx, stream, remote, target)
	return count, size, err
}

func unpackSMB1TarEncoding(ctx context.Context, stream io.Reader, remote, target string) (int64, int64, bool, error) {
	var count, size int64
	used := false
	reader := tar.NewReader(stream)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return count, size, used, nil
		}
		if err != nil {
			return count, size, used, err
		}
		name := strings.TrimPrefix(strings.TrimSuffix(header.Name, "/"), "./")
		if name == "." && header.Typeflag == tar.TypeDir {
			continue
		}
		if !fs.ValidPath(name) || strings.Contains(name, "\\") {
			return count, size, used, errors.New("SMB1 archive contains an invalid path")
		}
		if remote != "" {
			if name == remote && header.Typeflag == tar.TypeDir {
				continue
			}
			var underSource bool
			name, underSource = strings.CutPrefix(name, remote+"/")
			if !underSource {
				return count, size, used, errors.New("SMB1 archive contains an entry outside the selected directory")
			}
		}
		physicalName, err := encodeLogicalRel(nameEncodingLongV1, name)
		if err != nil {
			return count, size, used, &scheduler.FileFailure{Path: name, Err: stagingFailure(ctx, err)}
		}
		if physicalName != name {
			used = true
		}
		dest, err := safeLocal(target, physicalName)
		if err != nil {
			return count, size, used, err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			err = os.MkdirAll(dest, 0700)
			if err != nil {
				err = stagingFailure(ctx, err)
			}
		case tar.TypeReg:
			noteCapturePath(ctx, name)
			if mkErr := os.MkdirAll(filepath.Dir(dest), 0700); mkErr != nil {
				err = stagingFailure(ctx, mkErr)
				break
			}
			err = copyFile(ctx, dest, reader, os.FileMode(header.Mode)|0600, header.ModTime)
			if err == nil {
				noteCaptureFile(ctx)
				count++
				size += header.Size
			}
		default:
			err = errors.New("SMB1 archive contains a link or an unsupported special object")
		}
		if err != nil {
			return count, size, used, &scheduler.FileFailure{Path: name, Err: err}
		}
	}
}

// Samba can return exit 0 even when individual files are denied. Treat every
// diagnostic besides the two accounting lines as a failed capture.
func validateSMB1Summary(diagnostics string, count, size int64) error {
	lines := strings.Split(strings.TrimSpace(diagnostics), "\n")
	if count == 0 {
		return errors.New("SMB1 capture returned no readable regular files")
	}
	if len(lines) == 2 {
		files := smb1TarCount.FindStringSubmatch(lines[0])
		bytes := smb1TarBytes.FindStringSubmatch(lines[1])
		if len(files) == 2 && len(bytes) == 2 && files[1] == strconv.FormatInt(count, 10) && bytes[1] == strconv.FormatInt(size, 10) {
			return nil
		}
	}
	return fmt.Errorf("SMB1 capture is incomplete or accounting output is unexpected: %s", diagnostics)
}

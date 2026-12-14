package backup

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

func TestSourceCheckLocalAndSFTP(t *testing.T) {
	requireIntegrationRestic(t)
	svc := serviceFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	root := privateDir(t)
	local, err := svc.Create(ctx, CreateSource{Name: "Local fixture", Kind: "local", Path: root})
	if err != nil {
		t.Fatal(err)
	}
	check, err := svc.CheckSource(ctx, local.ID)
	if err != nil || check.Status != "ok" || check.CheckedAt == "" {
		t.Fatalf("local: %+v %v", check, err)
	}
	assertListed := func(id, status string, checked bool) {
		t.Helper()
		entries, e := svc.ListSources(ctx)
		if e != nil {
			t.Fatal(e)
		}
		for _, entry := range entries {
			if entry.ID == id {
				if entry.AccessStatus != status || (entry.AccessCheckedAt != "") != checked {
					t.Fatalf("stored check: %+v", entry)
				}
				return
			}
		}
		t.Fatal("missing source", id)
	}
	assertListed(local.ID, "ok", true)
	_, err = svc.UpdateSource(ctx, local.ID, CreateSource{Name: "Missing directory", Kind: "local", Path: filepath.Join(root, "absent")})
	if err != nil {
		t.Fatal(err)
	}
	assertListed(local.ID, "missing", false)
	check, err = svc.CheckSource(ctx, local.ID)
	if err != nil || check.Status != "missing" {
		t.Fatalf("missing local: %+v %v", check, err)
	}
	// A real SSH/SFTP server, with a controllable host key and authentication.
	signer := func() ssh.Signer {
		t.Helper()
		_, key, e := ed25519.GenerateKey(rand.Reader)
		if e != nil {
			t.Fatal(e)
		}
		signer, e := ssh.NewSignerFromKey(key)
		if e != nil {
			t.Fatal(e)
		}
		return signer
	}
	hostKey := signer()
	config := func(key ssh.Signer, allowNoAuth bool) *ssh.ServerConfig {
		cfg := &ssh.ServerConfig{NoClientAuth: allowNoAuth, PasswordCallback: func(m ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
			if m.User() == "fixture" && string(p) == "fixture-good-password" {
				return nil, nil
			}
			return nil, errors.New("invalid password")
		}}
		cfg.AddHostKey(key)
		return cfg
	}
	var active atomic.Pointer[ssh.ServerConfig]
	active.Store(config(hostKey, false))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	workers.Go(func() {
		for {
			socket, e := listener.Accept()
			if e != nil {
				return
			}
			workers.Go(func() {
				defer socket.Close()
				conn, channels, requests, e := ssh.NewServerConn(socket, active.Load())
				if e != nil {
					return
				}
				defer conn.Close()
				go ssh.DiscardRequests(requests)
				for channel := range channels {
					if channel.ChannelType() != "session" {
						_ = channel.Reject(ssh.UnknownChannelType, "session required")
						continue
					}
					stream, requests, e := channel.Accept()
					if e != nil {
						return
					}
					go func() {
						defer stream.Close()
						for req := range requests {
							if req.Type != "subsystem" || len(req.Payload) != 8 || string(req.Payload[4:]) != "sftp" {
								_ = req.Reply(false, nil)
								continue
							}
							_ = req.Reply(true, nil)
							srv, e := sftp.NewServer(stream, sftp.ReadOnly())
							if e != nil {
								return
							}
							defer srv.Close()
							_ = srv.Serve()
							return
						}
					}()
				}
			})
		}
	})
	defer func() { _ = listener.Close(); workers.Wait() }()
	input := CreateSource{Name: "SFTP fixture", Kind: "sftp", Host: listener.Addr().String(), Username: "fixture", Password: "fixture-good-password", Path: root}
	remote, err := svc.Create(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	expect := func(want string) {
		t.Helper()
		res, e := svc.CheckSource(ctx, remote.ID)
		if e != nil || res.Status != want || res.CheckedAt == "" || strings.Contains(res.Hint, "fixture-good-password") || strings.Contains(res.Hint, "fixture-bad-password") {
			t.Fatalf("SFTP check want %s: %+v %v", want, res, e)
		}
		assertListed(remote.ID, want, true)
	}
	expect("ok")
	// A blank edit keeps the previously saved password.
	input.Password = ""
	if _, err = svc.UpdateSource(ctx, remote.ID, input); err != nil {
		t.Fatal(err)
	}
	assertListed(remote.ID, "", false)
	expect("ok")
	// An actual host-key change is rejected; the first key is never replaced.
	active.Store(config(signer(), false))
	expect("host_key")
	active.Store(config(hostKey, false))
	expect("ok")
	input.Path = filepath.Join(root, "absent")
	if _, err = svc.UpdateSource(ctx, remote.ID, input); err != nil {
		t.Fatal(err)
	}
	expect("missing")
	input.Path = root
	input.Password = "fixture-bad-password"
	if _, err = svc.UpdateSource(ctx, remote.ID, input); err != nil {
		t.Fatal(err)
	}
	expect("auth_failed")
	// Explicitly clear credentials for a server that accepts authentication none.
	active.Store(config(hostKey, true))
	input.Password = ""
	input.ClearPassword = true
	if _, err = svc.UpdateSource(ctx, remote.ID, input); err != nil {
		t.Fatal(err)
	}
	_, _, ref, err := svc.source(ctx, remote.ID)
	if err != nil || ref != "" {
		t.Fatalf("password not removed: %q %v", ref, err)
	}
	expect("ok")
	// Probing never creates a backup run or a snapshot.
	snaps, err := svc.ListSnapshots(ctx, "")
	if err != nil || len(snaps) != 0 {
		t.Fatalf("probe created snapshots: %v %v", snaps, err)
	}
	runs, err := svc.RecentRuns(ctx)
	if err != nil || len(runs) != 0 {
		t.Fatalf("probe created runs: %v %v", runs, err)
	}
}

func TestRealSourceConnectionChecks(t *testing.T) {
	cases := []struct {
		name, hostEnv, userEnv, passwordEnv string
		input                               CreateSource
	}{
		{"SMB1", "BACKUPHUB_TEST_SMB1_HOST", "BACKUPHUB_TEST_SMB1_USER", "BACKUPHUB_TEST_SMB1_PASSWORD", CreateSource{Kind: "smb", Share: "fixture", Path: "subfolder"}},
		{"SMB2", "BACKUPHUB_TEST_SMB2_HOST", "BACKUPHUB_TEST_SMB1_USER", "BACKUPHUB_TEST_SMB1_PASSWORD", CreateSource{Kind: "smb", Share: "fixture", Path: "subfolder"}},
		{"SMB3", "BACKUPHUB_TEST_SMB_DUAL_HOST", "BACKUPHUB_TEST_SMB1_USER", "BACKUPHUB_TEST_SMB1_PASSWORD", CreateSource{Kind: "smb", Share: "fixture", Path: "subfolder"}},
		{"SFTP", "BACKUPHUB_TEST_SFTP_HOST", "BACKUPHUB_TEST_SFTP_USER", "BACKUPHUB_TEST_SFTP_PASSWORD", CreateSource{Kind: "sftp", Path: "/home/bhfixture/capture"}},
		{"PostgreSQL", "BACKUPHUB_TEST_PG1C_HOST", "BACKUPHUB_TEST_PG1C_USER", "BACKUPHUB_TEST_PG1C_PASSWORD", CreateSource{Kind: "postgres", Database: "backuphub_faults"}},
		{"PostgreSQL1C", "BACKUPHUB_TEST_PG1C_HOST", "BACKUPHUB_TEST_PG1C_USER", "BACKUPHUB_TEST_PG1C_PASSWORD", CreateSource{Kind: postgres1CKind, Database: "backuphub_faults"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host := os.Getenv(tc.hostEnv)
			if host == "" {
				t.Skip("requires disposable connector fixture")
			}
			requireIntegrationRestic(t)
			svc := serviceFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			input := tc.input
			input.Name = tc.name
			input.Host = host
			input.Username = os.Getenv(tc.userEnv)
			input.Password = os.Getenv(tc.passwordEnv)
			source, err := svc.Create(ctx, input)
			if err != nil {
				t.Fatal(err)
			}
			check, err := svc.CheckSource(ctx, source.ID)
			if err != nil || check.Status != "ok" {
				t.Fatalf("valid connection: %+v %v", check, err)
			}
			good := input.Password
			input.Password = "invalid-fixture-password"
			if _, err = svc.UpdateSource(ctx, source.ID, input); err != nil {
				t.Fatal(err)
			}
			check, err = svc.CheckSource(ctx, source.ID)
			if err != nil || check.Status == "ok" || strings.Contains(check.Hint, input.Password) {
				t.Fatalf("wrong password accepted or leaked: %+v %v", check, err)
			}
			input.Password = good
			switch input.Kind {
			case "smb":
				input.Path = "nonexistent-fixture-directory"
			case "sftp":
				input.Path = "/nonexistent-fixture-directory"
			default:
				input.Database = "nonexistent_fixture_database"
			}
			if _, err = svc.UpdateSource(ctx, source.ID, input); err != nil {
				t.Fatal(err)
			}
			check, err = svc.CheckSource(ctx, source.ID)
			if err != nil || check.Status == "ok" {
				t.Fatalf("missing resource accepted: %+v %v", check, err)
			}
		})
	}
}

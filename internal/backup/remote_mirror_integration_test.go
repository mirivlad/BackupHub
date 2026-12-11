package backup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRealIncrementalRemoteSnapshots(t *testing.T) {
	for _, tc := range []struct{ name, kind, hostEnv, userEnv, passwordEnv, localRoot string }{
		{"SMB2", "smb", "BACKUPHUB_TEST_SMB2_HOST", "BACKUPHUB_TEST_SMB1_USER", "BACKUPHUB_TEST_SMB1_PASSWORD", "/tmp/samba-fixture/subfolder"},
		{"SMB3", "smb", "BACKUPHUB_TEST_SMB_DUAL_HOST", "BACKUPHUB_TEST_SMB1_USER", "BACKUPHUB_TEST_SMB1_PASSWORD", "/tmp/samba-fixture/subfolder"},
		{"SFTP", "sftp", "BACKUPHUB_TEST_SFTP_HOST", "BACKUPHUB_TEST_SFTP_USER", "BACKUPHUB_TEST_SFTP_PASSWORD", "/home/bhfixture/capture"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := os.Getenv(tc.hostEnv)
			if host == "" {
				t.Skip("no real connector fixture")
			}
			requireIntegrationRestic(t)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			fixture, err := os.MkdirTemp(tc.localRoot, "mirror-fixture-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(fixture)
			if err = os.Chmod(fixture, 0755); err != nil {
				t.Fatal(err)
			}
			stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
			write := func(name string, size int, b byte, at time.Time) {
				t.Helper()
				p := filepath.Join(fixture, name)
				if err := os.WriteFile(p, bytes.Repeat([]byte{b}, size), 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(p, at, at); err != nil {
					t.Fatal(err)
				}
			}
			write("big", 8<<20, 1, stamp)
			write("small", 2<<20, 2, stamp)
			write("removed", 1024, 3, stamp)
			write("renamed", 1024, 4, stamp)
			service := serviceFixture(t)
			in := CreateSource{Name: tc.name + " incremental fixture", Kind: tc.kind, Host: host, Username: os.Getenv(tc.userEnv), Password: os.Getenv(tc.passwordEnv), Path: fixture}
			if tc.kind == "smb" {
				in.Share = "fixture"
				in.Path = "subfolder/" + filepath.Base(fixture)
			}
			source, err := service.Create(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("BACKUPHUB_INCREMENTAL_REMOTE_SOURCES", source.ID)
			job := createTestBackupJob(t, service, ctx, source, PrimaryStorageID)
			run := func(wantSuccess bool) {
				t.Helper()
				started := time.Now()
				defer func() { t.Logf("backup success=%v elapsed=%s", wantSuccess, time.Since(started)) }()
				if err := service.Manual(ctx, job.ID); err != nil {
					t.Fatal(err)
				}
				ran, err := service.scheduler.RunDue(ctx)
				if !ran || (err == nil) != wantSuccess {
					t.Fatalf("ran=%v success=%v err=%v", ran, wantSuccess, err)
				}
			}
			run(true)
			history, err := service.ListSnapshots(ctx, source.ID)
			if err != nil || len(history) != 1 {
				t.Fatalf("first: %v %v", history, err)
			}
			original := history[0]
			bigBefore, err := os.Stat(filepath.Join(original.Root, "big"))
			if err != nil {
				t.Fatal(err)
			}
			write("small", 2<<20, 5, stamp.Add(time.Second))
			if err = os.Remove(filepath.Join(fixture, "removed")); err != nil {
				t.Fatal(err)
			}
			if err = os.Rename(filepath.Join(fixture, "renamed"), filepath.Join(fixture, "newname")); err != nil {
				t.Fatal(err)
			}
			run(true)
			history, err = service.ListSnapshots(ctx, source.ID)
			if err != nil || len(history) != 2 {
				t.Fatalf("second: %v %v", history, err)
			}
			if original.Root != history[0].Root {
				t.Fatal("mirror path is not stable")
			}
			bigAfter, err := os.Stat(filepath.Join(history[0].Root, "big"))
			if err != nil || !os.SameFile(bigBefore, bigAfter) {
				t.Fatalf("unchanged file not reused: %v", err)
			}
			for _, snap := range history {
				out, err := service.RestoreToNewDirectory(ctx, snap.ID, nil)
				if err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(filepath.Join(out, "small"))
				if err != nil {
					t.Fatal(err)
				}
				if snap.ID == original.ID {
					if got[0] != 2 {
						t.Fatal("original version changed")
					}
					if _, err = os.Stat(filepath.Join(out, "removed")); err != nil {
						t.Fatal(err)
					}
				} else {
					if got[0] != 5 {
						t.Fatal("new version missing")
					}
					if _, err = os.Stat(filepath.Join(out, "removed")); !os.IsNotExist(err) {
						t.Fatal("deleted path restored", err)
					}
					if _, err = os.Stat(filepath.Join(out, "newname")); err != nil {
						t.Fatal(err)
					}
				}
			}
			// A source disappearing after a successful incremental snapshot must not
			// turn a cached tree into a new successful snapshot.
			if err = os.Rename(fixture, fixture+"-offline"); err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(fixture + "-offline")
			run(false)
			history, err = service.ListSnapshots(ctx, source.ID)
			if err != nil || len(history) != 2 {
				t.Fatalf("missing source published a snapshot: %v %v", history, err)
			}
		})
	}
}

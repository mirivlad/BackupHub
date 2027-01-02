package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mirivlad/BackupHub/internal/catalog"
	"github.com/mirivlad/BackupHub/internal/remotemount"
	"github.com/mirivlad/BackupHub/internal/scheduler"
	"github.com/mirivlad/BackupHub/internal/vault"
)

func TestRemoteMountModeCompatibility(t *testing.T) {
	c := CreateSource{Kind: "smb"}
	if e := normalizeCapture(&c, Settings{}); e != nil || c.CaptureMode != captureStaging {
		t.Fatalf("legacy default: %+v %v", c, e)
	}
	c = CreateSource{Kind: "sftp", CaptureMode: captureMountIncremental}
	if e := normalizeCapture(&c, Settings{}); e != nil || c.FullIntervalDays != 7 {
		t.Fatalf("interval default: %+v %v", c, e)
	}
	c = CreateSource{Kind: "sftp"}
	if e := normalizeCapture(&c, Settings{CaptureMode: captureMountIncremental, FullIntervalDays: 23}); e != nil || c.FullIntervalDays != 23 || c.CaptureMode != captureMountIncremental {
		t.Fatalf("old API edit: %+v %v", c, e)
	}
	c = CreateSource{Kind: "local", CaptureMode: captureMountFull}
	if normalizeCapture(&c, Settings{}) == nil {
		t.Fatal("mount permitted for local")
	}
	c = CreateSource{Kind: "smb", CaptureMode: captureMountIncremental, FullIntervalDays: 366}
	if normalizeCapture(&c, Settings{}) == nil {
		t.Fatal("invalid interval")
	}
	settings := Settings{Host: "server", Share: "share", Path: "dir", Username: "user"}
	k := mountedKey("source", settings, "ref")
	settings.CaptureMode = captureMountIncremental
	settings.FullIntervalDays = 1
	if mountedKey("source", settings, "ref") != k {
		t.Fatal("mode must not change mount path")
	}
	settings.Path = "different"
	if mountedKey("source", settings, "ref") == k {
		t.Fatal("remote path change must invalidate parent")
	}
}
func TestRealMountedBackupHubSources(t *testing.T) {
	if os.Getenv("BACKUPHUB_TEST_MOUNT_HELPER") != "1" {
		t.Skip("requires isolated mount-helper fixture")
	}
	requireIntegrationRestic(t)
	for _, spec := range []struct{ kind, host, share, path, fixture string }{
		{"smb", "127.0.0.1:1446", "fixture", `target dir`, "/tmp/bh-mount-smb3/target dir"},
		{"smb", "127.0.0.1:1447", "fixture", `target dir`, "/tmp/bh-mount-smb2/target dir"},
		{"smb", "127.0.0.1:1448", "общ", "Документы", "/tmp/bh-mount-smb20/Документы"},
		{"sftp", "127.0.0.1:2222", "", "/tmp/bh-mount-sftp/target dir", "/tmp/bh-mount-sftp/target dir"},
	} {
		t.Run(spec.kind+"-"+spec.host, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			svc := serviceFixture(t)
			in := CreateSource{Name: "existing source", Kind: spec.kind, Host: spec.host, Share: spec.share, Path: spec.path, Username: "bhfixture", Password: "lab-only-test-password"}
			payload := filepath.Join(spec.fixture, "payload")
			write := func(v string) {
				t.Helper()
				if e := os.WriteFile(payload, []byte(v), 0644); e != nil {
					t.Fatal(e)
				}
			}
			write("version one")
			src, e := svc.Create(ctx, in)
			if e != nil {
				t.Fatal(e)
			}
			_, _, oldRef, e := svc.source(ctx, src.ID)
			if e != nil {
				t.Fatal(e)
			}
			job := createTestBackupJob(t, svc, ctx, src, "primary")
			run := func(expected int) Snapshot {
				t.Helper()
				if e := svc.Manual(ctx, job.ID); e != nil {
					t.Fatal(e)
				}
				if ran, e := svc.scheduler.RunDue(ctx); e != nil || !ran {
					t.Fatalf("run=%v err=%v", ran, e)
				}
				snaps, e := svc.ListSnapshots(ctx, src.ID)
				if e != nil || len(snaps) != expected {
					runs, _ := svc.RecentRuns(ctx)
					t.Fatalf("snapshots=%+v error=%v runs=%+v", snaps, e, runs)
				}
				return snaps[0]
			}
			restore := func(s Snapshot, want string) {
				t.Helper()
				raw, e := svc.repo.run(ctx, nil, "dump", s.ResticID, filepath.Join(s.Root, "payload"))
				if e != nil || string(raw) != want {
					t.Fatalf("restore %s: %q want=%q err=%v", s.ID, raw, want, e)
				}
			}
			assertProgress := func(transport string) {
				t.Helper()
				_, progress := requireLatestFinalProgress(t, svc, "completed")
				if progress.Transport != transport || progress.SourceKind != spec.kind {
					t.Fatalf("mount progress metadata transport=%s kind=%s: %+v", transport, spec.kind, progress)
				}
				if transport == "staging" {
					read := requireProgressPhase(t, progress, "read", "done")
					if read.Bytes == 0 || read.Files == 0 || read.CurrentPath == "" {
						t.Fatalf("staging read progress incomplete: %+v", read)
					}
				} else {
					read := requireProgressPhase(t, progress, "read", "skipped")
					if read.Detail == "" {
						t.Fatalf("direct read skip reason missing: %+v", read)
					}
				}
				restic := requireProgressPhase(t, progress, "restic", "done")
				if restic.FinishedAt == nil || progress.NewDataBytes == nil {
					t.Fatalf("mounted restic progress incomplete: %+v", progress)
				}
				if transport == "staging" && (restic.Bytes == 0 || restic.Files == 0) {
					t.Fatalf("staging restic progress counters missing: %+v", restic)
				}
			}
			classic := run(1)
			assertProgress("staging")
			restore(classic, "version one")
			in.Password = ""
			in.CaptureMode = captureMountIncremental
			in.FullIntervalDays = 7
			updated, e := svc.UpdateSource(ctx, src.ID, in)
			if e != nil {
				t.Fatal(e)
			}
			_, settings, ref, e := svc.source(ctx, src.ID)
			if e != nil || ref != oldRef || updated.ID != src.ID || updated.Path != spec.path || updated.Host != spec.host || updated.Share != spec.share || settings.CaptureMode != captureMountIncremental {
				t.Fatalf("source changed unexpectedly: %+v, %v", updated, e)
			}
			// Exercise the exact selected transport, persist its result, and release
			// the mount before any scheduled backup can start.
			check, e := svc.CheckSource(ctx, src.ID)
			if e != nil || check.Status != "ok" || check.CheckedAt == "" {
				t.Fatalf("mounted access check: %+v %v", check, e)
			}
			if _, e = remotemount.Current(remotemount.Target(mountedKey(src.ID, settings, ref)), spec.kind); e == nil {
				t.Fatal("mount leaked after source check")
			}
			list, e := svc.ListSources(ctx)
			if e != nil || len(list) != 1 || list[0].CaptureMode != captureMountIncremental || list[0].AccessStatus != "ok" {
				t.Fatalf("source catalog: %+v %v", list, e)
			}
			full := run(2)
			assertProgress("direct")
			if spec.host == "127.0.0.1:1448" {
				_, learned, _, le := svc.source(ctx, src.ID)
				if le != nil || learned.LastSMBDialect != "2.0" {
					t.Fatalf("SMB2.0 not remembered: %+v %v", learned, le)
				}
			}
			restore(full, "version one")
			if full.Consistency != "best_effort" || !strings.HasPrefix(full.Root, remotemount.Root+"/") {
				t.Fatalf("expected full mounted snapshot: %+v", full)
			}
			if _, e = remotemount.Current(full.Root, spec.kind); e == nil {
				t.Fatal("mount leaked after full job")
			}
			files, e := svc.Files(ctx, full.ID)
			if e != nil {
				t.Fatal(e)
			}
			for _, f := range files {
				if strings.Contains(f.Path, "outside") {
					t.Fatalf("source escaped selected subdir: %+v", f)
				}
			}
			time.Sleep(1100 * time.Millisecond)
			write("version two")
			incremental := run(3)
			assertProgress("direct")
			restore(incremental, "version two")
			restore(full, "version one")
			restore(classic, "version one")
			if incremental.Consistency != metadataIncremental || incremental.Root != full.Root {
				t.Fatalf("wrong incremental snapshot: %+v", incremental)
			}
			opts, e := svc.mountedReadOptions(ctx, src.ID, "primary", full.Root, spec.kind, settings, time.Now().Add(8*24*time.Hour))
			if e != nil || !opts.force {
				t.Fatalf("periodic refresh not enforced: %+v %v", opts, e)
			}
			// Same size and timestamps deliberately hide the change; the snapshot is
			// marked metadata_incremental, never advertised as source freshness.
			st, e := os.Stat(payload)
			if e != nil {
				t.Fatal(e)
			}
			write("version six")
			if e = os.Chtimes(payload, st.ModTime(), st.ModTime()); e != nil {
				t.Fatal(e)
			}
			reused := run(4)
			assertProgress("direct")
			restore(reused, "version two")
			in.CaptureMode = captureMountFull
			if _, e = svc.UpdateSource(ctx, src.ID, in); e != nil {
				t.Fatal(e)
			}
			forced := run(5)
			restore(forced, "version six")
			summary, e := svc.SourceSnapshotSummaries(ctx)
			if e != nil || len(summary) != 1 || summary[0].Count != 5 || summary[0].Latest.ID != forced.ID {
				t.Fatalf("snapshot summary: %+v %v", summary, e)
			}
			page, e := svc.SnapshotPage(ctx, SnapshotFilter{SourceID: src.ID, Limit: 2, Offset: 3})
			if e != nil || page.Total != 5 || len(page.Snapshots) != 2 || page.Snapshots[1].ID != classic.ID {
				t.Fatalf("snapshot page: %+v %v", page, e)
			}
			if forced.Consistency != "best_effort" {
				t.Fatalf("full read not marked: %+v", forced)
			}
			if _, e = remotemount.Current(forced.Root, spec.kind); e == nil {
				t.Fatal("mount leaked")
			}
			t.Logf("classic -> mounted full -> incremental -> metadata blind spot -> forced full; source %s retained", src.ID)
		})
	}
}

// The isolated fixture runs this client as backuphub, not root.
func TestRealRemoteMountLeaseAndKey(t *testing.T) {
	if os.Getenv("BACKUPHUB_TEST_MOUNT_HELPER") != "1" {
		t.Skip("requires isolated mount-helper fixture")
	}
	requireIntegrationRestic(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	svc := serviceFixture(t)
	raw, e := os.ReadFile("/tmp/bh-mount-key")
	if e != nil {
		t.Fatal(e)
	}
	src, e := svc.Create(ctx, CreateSource{Name: "key fixture", Kind: "sftp", Host: "127.0.0.1:2222", Path: "/tmp/bh-mount-sftp/target dir", Username: "bhfixture", AuthMethod: "key", PrivateKey: string(raw), KeyPassphrase: "lab-passphrase", CaptureMode: captureMountFull})
	if e != nil {
		t.Fatal(e)
	}
	_, settings, ref, e := svc.source(ctx, src.ID)
	if e != nil {
		t.Fatal(e)
	}
	secret, e := svc.vault.Get(ctx, ref)
	if e != nil {
		t.Fatal(e)
	}
	mountCtx, stop := context.WithCancel(ctx)
	defer stop()
	lease, e := svc.mountRemote(mountCtx, src, settings, string(secret), ref)
	if e != nil {
		t.Fatal(e)
	}
	if e = lease.Check(); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(lease.Path(), "should-not-write"), []byte("test"), 0600); e == nil {
		t.Fatal("remote mount allowed a write")
	}
	if other, e := svc.mountRemote(ctx, src, settings, string(secret), ref); e == nil {
		other.Close()
		t.Fatal("concurrent mount of same key accepted")
	}
	root := lease.Path()
	stop()
	lease.Close()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, e = remotemount.Current(root, "sftp"); e != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cancelled mount was not detached")
		}
		time.Sleep(50 * time.Millisecond)
	}
	job := createTestBackupJob(t, svc, ctx, src, "primary")
	if e = svc.Manual(ctx, job.ID); e != nil {
		t.Fatal(e)
	}
	if ran, e := svc.scheduler.RunDue(ctx); e != nil || !ran {
		t.Fatalf("key backup run=%v err=%v", ran, e)
	}
	snaps, e := svc.ListSnapshots(ctx, src.ID)
	if e != nil || len(snaps) != 1 {
		runs, _ := svc.RecentRuns(ctx)
		t.Fatalf("key backup: %+v %v runs=%+v", snaps, e, runs)
	}
	// A pin mismatch must stop the existing source before another mount.
	if _, e = svc.catalog.DB.ExecContext(ctx, "UPDATE ssh_trusted_hosts SET public_key=? WHERE source_id=?", []byte("different host key"), src.ID); e != nil {
		t.Fatal(e)
	}
	if e = svc.Manual(ctx, job.ID); e != nil {
		t.Fatal(e)
	}
	if ran, e := svc.scheduler.RunDue(ctx); !ran || !errors.Is(e, scheduler.ErrSSHHostKeyChanged) {
		t.Fatalf("pin mismatch must be reported: run=%v err=%v", ran, e)
	}
	snaps, e = svc.ListSnapshots(ctx, src.ID)
	if e != nil || len(snaps) != 1 {
		t.Fatalf("pin mismatch published a snapshot: %+v %v", snaps, e)
	}
	runs, e := svc.RecentRuns(ctx)
	if e != nil || len(runs) < 2 || runs[0].State == "completed" {
		t.Fatalf("pin mismatch not rejected: %+v %v", runs, e)
	}
	t.Log("encrypted key reused, read-only verified, duplicate lease rejected, cancellation cleaned mount, changed pin blocked")
}

func TestRememberSMBDialect(t *testing.T) {
	ctx := context.Background()
	c, e := catalog.Open(privateDir(t))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = c.Close() })
	if e = vault.Initialize(c); e != nil {
		t.Fatal(e)
	}
	v, e := vault.Open(c)
	if e != nil {
		t.Fatal(e)
	}
	svc := &Service{catalog: c, vault: v, repo: &repository{path: filepath.Join(c.DataDir, "repository")}, stageDir: filepath.Join(c.DataDir, "staging"), wake: make(chan struct{}, 1)}
	in := CreateSource{Name: "legacy", Kind: "smb", Host: "files.local", Share: "общ", Path: "Документы", Username: "user", Password: "fixture-only", CaptureMode: captureMountIncremental}
	src, e := svc.Create(ctx, in)
	if e != nil {
		t.Fatal(e)
	}
	_, settings, ref, e := svc.source(ctx, src.ID)
	if e != nil {
		t.Fatal(e)
	}
	if settings.SMBDialect != "auto" {
		t.Fatal(settings.SMBDialect)
	}
	// Simulate the rc1 settings JSON without the new mode field.
	if _, e = svc.catalog.DB.ExecContext(ctx, "UPDATE sources SET settings_json=json_remove(settings_json,'$.SMBDialect') WHERE id=?", src.ID); e != nil {
		t.Fatal(e)
	}
	_, settings, ref, e = svc.source(ctx, src.ID)
	if e != nil {
		t.Fatal(e)
	}
	if e = svc.rememberSMBDialect(ctx, src.ID, settings, ref, "2.0"); e != nil {
		t.Fatal(e)
	}
	list, e := svc.ListSources(ctx)
	if e != nil || len(list) != 1 || list[0].LastSMBDialect != "2.0" || list[0].SMBDialect != "auto" {
		t.Fatalf("%+v %v", list, e)
	}
	in.Password = ""
	updated, e := svc.UpdateSource(ctx, src.ID, in)
	if e != nil {
		t.Fatal(e)
	}
	if updated.LastSMBDialect != "2.0" {
		t.Fatal("lost cache after editing legacy source", updated)
	}
	_, before, ref, e := svc.source(ctx, src.ID)
	if e != nil {
		t.Fatal(e)
	}
	in.SMBDialect = "3.1.1"
	updated, e = svc.UpdateSource(ctx, src.ID, in)
	if e != nil || updated.LastSMBDialect != "" || updated.SMBDialect != "3.1.1" {
		t.Fatalf("%+v %v", updated, e)
	}
	if e = svc.rememberSMBDialect(ctx, src.ID, before, ref, "2.0"); e != nil {
		t.Fatal(e)
	}
	_, after, _, e := svc.source(ctx, src.ID)
	if e != nil || after.LastSMBDialect != "" || after.SMBDialect != "3.1.1" {
		t.Fatalf("stale config overwrote current: %+v %v", after, e)
	}
	in.SMBDialect = "1.0"
	if _, e = svc.UpdateSource(ctx, src.ID, in); e == nil {
		t.Fatal("SMB1 accepted")
	}
}

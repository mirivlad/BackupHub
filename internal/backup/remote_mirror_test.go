package backup

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestRemoteMirrorGenerations(t *testing.T) {
	ctx := context.Background()
	base := privateDir(t)
	src := privateDir(t)
	fixed := time.Now().Add(-time.Hour).Truncate(time.Second)
	write := func(name string, size int, b byte, stamp time.Time) {
		t.Helper()
		p := filepath.Join(src, name)
		if err := os.WriteFile(p, bytes.Repeat([]byte{b}, size), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	write("big", 32<<20, 1, fixed)
	write("small", 2<<20, 2, fixed)
	write("deleted", 1024, 3, fixed)
	write("rename", 1024, 4, fixed)
	// Reference capture: the existing complete-download path, no mirror.
	for attempt := 1; attempt <= 2; attempt++ {
		stage := privateDir(t)
		started := time.Now()
		entries, err := os.ReadDir(src)
		if err != nil {
			t.Fatal(err)
		}
		var payload int64
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil {
				t.Fatal(err)
			}
			name := entry.Name()
			remote := filepath.Join(src, name)
			err = captureRemoteFile(ctx, filepath.Join(stage, name), name, info, func() (io.ReadCloser, error) { return os.Open(remote) }, func() (fs.FileInfo, error) { return os.Stat(remote) })
			if err != nil {
				t.Fatal(err)
			}
			payload += info.Size()
		}
		t.Logf("full baseline %d: payload=%d logical_write=%d allocated_file_blocks=%d elapsed=%s", attempt, payload, payload, allocatedFixtureBytes(t, stage), time.Since(started))
		if err = os.RemoveAll(stage); err != nil {
			t.Fatal(err)
		}
	}
	var previous string
	run := func(fail bool) (int64, int64, time.Duration) {
		t.Helper()
		start := time.Now()
		m, err := openRemoteMirror(ctx, base, "source1", "sftp", "ref", Settings{Host: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		defer m.close()
		stage, err := os.MkdirTemp(base, "test-stage-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(stage)
		entries, err := os.ReadDir(src)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			info, err := e.Info()
			if err != nil {
				t.Fatal(err)
			}
			name := e.Name()
			remote := filepath.Join(src, name)
			err = captureRemoteFile(context.WithValue(ctx, mirrorContextKey{}, m), filepath.Join(stage, name), name, info, func() (io.ReadCloser, error) { return os.Open(remote) }, func() (fs.FileInfo, error) { return os.Stat(remote) })
			if err != nil {
				t.Fatal(err)
			}
			if fail {
				if m.tree != previous {
					t.Fatal("cache path changed")
				}
				return m.downloaded, m.reused, time.Since(start)
			}
		}
		t.Logf("mirror peak allocated file blocks: %d bytes", allocatedFixtureBytes(t, m.tree, stage))
		if err = m.promote(ctx, stage, base); err != nil {
			t.Fatal(err)
		}
		previous = m.tree
		return m.downloaded, m.reused, time.Since(start)
	}
	d, r, elapsed := run(false)
	t.Logf("first: downloaded=%d reused=%d elapsed=%s", d, r, elapsed)
	if d != (34<<20)+2048 || r != 0 {
		t.Fatalf("first: %d %d", d, r)
	}
	d, r, elapsed = run(false)
	t.Logf("unchanged: downloaded=%d reused=%d elapsed=%s", d, r, elapsed)
	if d != 0 || r != (34<<20)+2048 {
		t.Fatalf("unchanged: %d %d", d, r)
	}
	write("small", 2<<20, 7, fixed.Add(time.Second))
	d, r, elapsed = run(false)
	t.Logf("changed 2MiB file: downloaded=%d reused=%d elapsed=%s", d, r, elapsed)
	if d != 2<<20 || r != (32<<20)+2048 {
		t.Fatalf("changed: %d %d", d, r)
	}
	if err := os.Remove(filepath.Join(src, "deleted")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(src, "rename"), filepath.Join(src, "newname")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(src, "small"), 0640); err != nil {
		t.Fatal(err)
	}
	run(true)
	if _, err := os.Stat(filepath.Join(previous, "deleted")); err != nil {
		t.Fatal("failed walk replaced previous tree", err)
	}
	d, r, _ = run(false)
	if d != (2<<20)+1024 || r != 32<<20 {
		t.Fatalf("metadata/rename: %d %d", d, r)
	}
	for _, name := range []string{"deleted", "rename"} {
		if _, err := os.Stat(filepath.Join(previous, name)); !os.IsNotExist(err) {
			t.Fatalf("stale path %s: %v", name, err)
		}
	}
	if info, err := os.Stat(filepath.Join(previous, "small")); err != nil || info.Mode().Perm() != 0640 {
		t.Fatalf("metadata lost: %v %v", info, err)
	}
	// Local corruption with preserved size and mtime must not be reused.
	p := filepath.Join(previous, "big")
	if err := os.WriteFile(p, bytes.Repeat([]byte{9}, 32<<20), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, fixed, fixed); err != nil {
		t.Fatal(err)
	}
	d, _, _ = run(false)
	if d != 32<<20 {
		t.Fatalf("corrupted cache reused: %d", d)
	}
	// Full refresh catches same-size/same-mtime remote edits, which are
	// otherwise indistinguishable by this protocol metadata.
	write("big", 32<<20, 8, fixed)
	// Negative control: same observed remote metadata can hide an edit.
	// This documents why metadata mode must never be treated as verified
	// source freshness, even when Restic verifies repository integrity.
	d, r, _ = run(false)
	if d != 0 || r != (34<<20)+1024 {
		t.Fatalf("expected metadata-only blind spot: %d %d", d, r)
	}
	stale, err := os.ReadFile(filepath.Join(previous, "big"))
	if err != nil || stale[0] != 1 {
		t.Fatal("negative control did not reproduce the metadata blind spot", err)
	}
	statePath := filepath.Join(filepath.Dir(previous), "state.json")
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	d, r, _ = run(false)
	if d != (34<<20)+1024 || r != 0 {
		t.Fatalf("full refresh: %d %d", d, r)
	}
	data, err := os.ReadFile(filepath.Join(previous, "big"))
	if err != nil || data[0] != 8 {
		t.Fatal("full refresh missed content", err)
	}
}

func TestRemoteMirrorRejectsShortAndChangingFile(t *testing.T) {
	ctx := context.Background()
	src := filepath.Join(privateDir(t), "source")
	if err := os.WriteFile(src, []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	dest := privateDir(t)
	if err = captureRemoteFile(ctx, filepath.Join(dest, "short"), "short", info, func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader([]byte("x"))), nil }, func() (fs.FileInfo, error) { return info, nil }); err == nil {
		t.Fatal("short file accepted")
	}
	if err = captureRemoteFile(ctx, filepath.Join(dest, "changed"), "changed", info, func() (io.ReadCloser, error) { return os.Open(src) }, func() (fs.FileInfo, error) { return nil, os.ErrNotExist }); err == nil {
		t.Fatal("disappearing file accepted")
	}
}

func TestRemoteMirrorOptInAndLock(t *testing.T) {
	t.Setenv("BACKUPHUB_INCREMENTAL_REMOTE_SOURCES", "source1, source2")
	if !mirrorEnabled("source1", "smb") || !mirrorEnabled("source2", "sftp") || mirrorEnabled("other", "smb") || mirrorEnabled("source1", "smb1") {
		t.Fatal("invalid opt-in")
	}
	base := privateDir(t)
	m, err := openRemoteMirror(context.Background(), base, "source1", "smb", "ref", Settings{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.close()
	other, err := openRemoteMirror(context.Background(), base, "source1", "smb", "ref", Settings{})
	if err == nil {
		other.close()
		t.Fatal("concurrent mirror access allowed")
	}
	if err = os.Rename(base, base+"-old"); err != nil {
		t.Fatal(err)
	}
	defer os.Rename(base+"-old", base)
	if err = os.Mkdir(base, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(base)
	if err = m.checkBase(base); err == nil {
		t.Fatal("replaced staging volume accepted")
	}
}

func TestRemoteMirrorInventoryRejectsPartialListing(t *testing.T) {
	ctx := context.Background()
	m, err := openRemoteMirror(ctx, privateDir(t), "source1", "smb", "ref", Settings{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.close()
	p := filepath.Join(privateDir(t), "file")
	if err = os.WriteFile(p, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err = m.observe(name, info); err != nil {
			t.Fatal(err)
		}
	}
	if err = m.validateObservation("a", info); err != nil {
		t.Fatal(err)
	}
	if err = m.validateComplete(); err == nil {
		t.Fatal("missing second directory entry accepted")
	}
	if err = m.validateObservation("new", info); err == nil {
		t.Fatal("unexpected second directory entry accepted")
	}
	if err = m.validateObservation("a", info); err == nil {
		t.Fatal("duplicate second directory entry accepted")
	}
}

// Count unique allocated regular-file blocks, not logical sizes of hardlinks.
func allocatedFixtureBytes(t *testing.T, paths ...string) int64 {
	t.Helper()
	seen := map[[2]uint64]bool{}
	var bytes int64
	for _, path := range paths {
		err := filepath.WalkDir(path, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !e.Type().IsRegular() {
				return nil
			}
			info, err := e.Info()
			if err != nil {
				return err
			}
			st := info.Sys().(*syscall.Stat_t)
			key := [2]uint64{uint64(st.Dev), st.Ino}
			if !seen[key] {
				seen[key] = true
				bytes += st.Blocks * 512
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return bytes
}

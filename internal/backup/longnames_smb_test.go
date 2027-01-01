package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type smbLongFixture struct {
	dir, file, root, marker string
	dirPath, filePath       string
	rootPath, nestedPath    string
	rootBytes, nestedBytes  []byte
	listingBytes            []byte
}

func loadSMBLongFixture(t *testing.T) smbLongFixture {
	t.Helper()
	fsRoot := os.Getenv("BACKUPHUB_TEST_SMB_LONG_FS")
	if fsRoot == "" {
		t.Skip("no long-name SMB fixture configured")
	}
	f := smbLongFixture{
		dir:        strings.Repeat("я", 127) + ".dir",
		file:       strings.Repeat("ж", 127) + ".pdf",
		root:       strings.Repeat("а", 127) + ".bin",
		marker:     "~bh1.1.1.abc",
		dirPath:    filepath.Join(fsRoot, strings.Repeat("я", 127)+".dir"),
		rootPath:   filepath.Join(fsRoot, strings.Repeat("а", 127)+".bin"),
		nestedPath: filepath.Join(fsRoot, "nested", "файл.txt"),
	}
	f.filePath = filepath.Join(f.dirPath, f.file)
	for name, path := range map[string]string{"long file": f.filePath, "long root": f.rootPath, "nested": f.nestedPath, "marker": filepath.Join(fsRoot, f.marker)} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("fixture %s missing at %s: %v", name, path, err)
		}
		if name == "nested" || name == "marker" {
			continue
		}
		if info.Size() != 1852912 {
			t.Fatalf("fixture %s size=%d", name, info.Size())
		}
	}
	if len([]byte(f.dir)) != 258 || len([]byte(f.file)) != 258 {
		t.Fatalf("fixture components are not 258 bytes: %d %d", len([]byte(f.dir)), len([]byte(f.file)))
	}
	var err error
	if f.rootBytes, err = os.ReadFile(f.rootPath); err != nil {
		t.Fatal(err)
	}
	if f.nestedBytes, err = os.ReadFile(f.filePath); err != nil {
		t.Fatal(err)
	}
	if f.listingBytes, err = os.ReadFile(f.nestedPath); err != nil {
		t.Fatal(err)
	}
	if string(f.listingBytes) != "nested long fixture\n" {
		t.Fatalf("nested fixture mismatch: %q", f.listingBytes)
	}
	return f
}

func longFixtureUser() (string, string) {
	user := os.Getenv("BACKUPHUB_TEST_SMB_LONG_USER")
	if user == "" {
		user = os.Getenv("BACKUPHUB_TEST_SMB1_USER")
	}
	password := os.Getenv("BACKUPHUB_TEST_SMB_LONG_PASSWORD")
	if password == "" {
		password = os.Getenv("BACKUPHUB_TEST_SMB1_PASSWORD")
	}
	return user, password
}

func assertLongFixtureSnapshot(t *testing.T, ctx context.Context, svc *Service, snap Snapshot, f smbLongFixture) {
	t.Helper()
	files, err := svc.Files(ctx, snap.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]File{}
	for _, item := range files {
		got[item.Path] = item
		if strings.HasPrefix(item.Path, longComponentPrefix) && item.Path != f.marker {
			t.Fatalf("synthetic staging component leaked into logical files: %q", item.Path)
		}
	}
	for _, want := range []string{"nested", "nested/файл.txt", f.marker, f.dir, f.dir + "/" + f.file, f.root} {
		if _, ok := got[want]; !ok {
			t.Fatalf("logical inventory missing %q: %v", want, got)
		}
	}
	if got[f.dir+"/"+f.file].Size != 1852912 || got[f.root].Size != 1852912 {
		t.Fatalf("long file size lost: %+v", got)
	}
	rootPage, err := svc.BrowseSnapshot(ctx, snap.ID, ".", "", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	var rootFound bool
	for _, item := range rootPage.Files {
		if item.Path == f.root && item.Name == f.root && item.Size == 1852912 {
			rootFound = true
		}
		if strings.HasPrefix(item.Path, longComponentPrefix) && item.Path != f.marker {
			t.Fatalf("synthetic name in browser root: %+v", item)
		}
	}
	if !rootFound {
		t.Fatalf("long root file missing from browser: %+v", rootPage.Files)
	}
	inner, err := svc.BrowseSnapshot(ctx, snap.ID, f.dir, "", 0, 20)
	if err != nil || len(inner.Files) != 1 || inner.Files[0].Path != f.dir+"/"+f.file || inner.Files[0].Name != f.file {
		t.Fatalf("browser inside long directory: %+v %v", inner, err)
	}
	search, err := svc.BrowseSnapshot(ctx, snap.ID, ".", "pdf", 0, 20)
	if err != nil || len(search.Files) != 1 || search.Files[0].Path != f.dir+"/"+f.file {
		t.Fatalf("search for long name: %+v %v", search, err)
	}

	// Full content SHA-256 through single-file download.
	for _, tc := range []struct {
		path string
		want []byte
	}{{f.root, f.rootBytes}, {f.dir + "/" + f.file, f.nestedBytes}} {
		recorder := httptest.NewRecorder()
		if err := svc.Download(ctx, snap.ID, []string{tc.path}, true, recorder); err != nil {
			t.Fatalf("single download %q: %v", tc.path, err)
		}
		gotSum := sha256.Sum256(recorder.Body.Bytes())
		wantSum := sha256.Sum256(tc.want)
		if gotSum != wantSum || recorder.Body.Len() != 1852912 {
			t.Fatalf("single download %q SHA/size mismatch: %s %d", tc.path, hex.EncodeToString(gotSum[:]), recorder.Body.Len())
		}
		if got := recorder.Header().Get("Content-Disposition"); !strings.Contains(got, "filename*=") || strings.Contains(got, longComponentPrefix) {
			t.Fatalf("download header %q", got)
		}
	}
	// ZIP of the long directory and whole snapshot keeps original names and hashes.
	for _, tc := range []struct {
		name  string
		paths []string
		want  map[string][]byte
	}{
		{"folder", []string{f.dir}, map[string][]byte{f.dir + "/" + f.file: f.nestedBytes}},
		{"full", nil, map[string][]byte{
			f.dir + "/" + f.file: f.nestedBytes,
			f.root:               f.rootBytes,
			"nested/файл.txt":    f.listingBytes,
			f.marker:             []byte("literal reserved prefix\n"),
		}},
	} {
		t.Run("zip-"+tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			if err := svc.Download(ctx, snap.ID, tc.paths, false, recorder); err != nil {
				t.Fatal(err)
			}
			entries, _, hashes := readZipEntries(t, recorder.Body.Bytes())
			for name, want := range tc.want {
				got, ok := entries[name]
				if !ok {
					t.Fatalf("ZIP missing %q; entries=%v", name, keys(entries))
				}
				gotSum := sha256.Sum256(got)
				wantSum := sha256.Sum256(want)
				if gotSum != wantSum {
					t.Fatalf("ZIP content SHA mismatch for %q", name)
				}
				if hashes[name] != hex.EncodeToString(wantSum[:]) {
					t.Fatalf("ZIP manifest SHA mismatch for %q", name)
				}
			}
			for name := range entries {
				if strings.HasPrefix(name, longComponentPrefix) && name != f.marker {
					t.Fatalf("synthetic ZIP entry %q", name)
				}
			}
		})
	}

	// Restore verification covers explicit long selection without local NAME_MAX failure.
	repo, err := svc.repositoryFor(ctx, snap.RepositoryID)
	if err != nil {
		t.Fatal(err)
	}
	runID := "check-" + snap.ID
	filesChecked, bytesChecked, err := svc.runRestoreCheck(ctx, repo, VerificationRun{ID: runID, SnapshotID: snap.ID, Selection: f.dir + "/" + f.file}, func(float64) {})
	if err != nil || filesChecked != 1 || bytesChecked != 1852912 {
		t.Fatalf("restore check explicit long path: files=%d bytes=%d err=%v", filesChecked, bytesChecked, err)
	}
	if _, err = svc.RestoreToNewDirectory(ctx, snap.ID, []string{f.root}); !errors.Is(err, ErrRestoreNameTooLong) {
		t.Fatalf("incompatible local restore must fail explicitly, got %v", err)
	}
	dest, err := svc.RestoreToNewDirectory(ctx, snap.ID, []string{"nested/файл.txt"})
	if err != nil {
		t.Fatalf("regular restore failed: %v", err)
	}
	restored, err := os.ReadFile(filepath.Join(dest, "nested", "файл.txt"))
	if err != nil || !bytes.Equal(restored, f.listingBytes) {
		t.Fatalf("regular restore content mismatch: %q %v", restored, err)
	}
	assertCompatibleLongRestore(t, ctx, svc, snap, f)
}

func assertCompatibleLongRestore(t *testing.T, ctx context.Context, svc *Service, snap Snapshot, f smbLongFixture) {
	t.Helper()
	compat := os.Getenv("BACKUPHUB_TEST_LONG_COMPAT_DIR")
	if compat == "" {
		return
	}
	compatInfo, err := os.Lstat(compat)
	if err != nil || !compatInfo.IsDir() {
		t.Fatalf("compatible restore directory unavailable: %v", err)
	}
	originalDataDir := svc.catalog.DataDir
	svc.catalog.DataDir = compat
	defer func() { svc.catalog.DataDir = originalDataDir }()
	// Selective restore with the original 258-byte component.
	dest, err := svc.RestoreToNewDirectory(ctx, snap.ID, []string{f.root})
	if err != nil {
		t.Fatalf("selective restore to compatible filesystem failed: %v", err)
	}
	restoredPath := filepath.Join(dest, f.root)
	got, err := os.ReadFile(restoredPath)
	if err != nil || !bytes.Equal(got, f.rootBytes) {
		_ = os.RemoveAll(dest)
		t.Fatalf("compatible restore content mismatch: %v", err)
	}
	info, err := os.Lstat(restoredPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() != 1852912 {
		_ = os.RemoveAll(dest)
		t.Fatalf("compatible restore metadata mismatch: %+v %v", info, err)
	}
	if err = os.RemoveAll(dest); err != nil {
		t.Fatalf("cleanup compatible selective restore: %v", err)
	}
	// Full snapshot restore keeps long directories, nested long files and the
	// literal reserved-prefix name on a filesystem that supports them.
	dest, err = svc.RestoreToNewDirectory(ctx, snap.ID, nil)
	if err != nil {
		t.Fatalf("full restore to compatible filesystem failed: %v", err)
	}
	defer func() { _ = os.RemoveAll(dest) }()
	for name, want := range map[string][]byte{
		f.root:                              f.rootBytes,
		filepath.Join(f.dir, f.file):        f.nestedBytes,
		filepath.Join("nested", "файл.txt"): f.listingBytes,
		f.marker:                            []byte("literal reserved prefix\n"),
	} {
		got, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("compatible full restore mismatch for %q: %v", name, err)
		}
	}
}

func TestRealSMBLongNamesStaging(t *testing.T) {
	fixture := loadSMBLongFixture(t)
	requireIntegrationRestic(t)
	user, password := longFixtureUser()
	if user == "" || password == "" {
		t.Skip("no long-name SMB credentials configured")
	}
	modern := os.Getenv("BACKUPHUB_TEST_SMB_LONG_HOST")
	legacy := os.Getenv("BACKUPHUB_TEST_SMB_LONG_SMB1_HOST")
	for _, tc := range []struct{ name, host string }{{"modern", modern}, {"smb1", legacy}} {
		if tc.host == "" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			svc := serviceFixture(t)
			source, err := svc.Create(ctx, CreateSource{Name: "Long SMB staging " + tc.name, Kind: "smb", Host: tc.host, Share: "long", Path: "data", Username: user, Password: password})
			if err != nil {
				t.Fatal(err)
			}
			job := createTestBackupJob(t, svc, ctx, source, PrimaryStorageID)
			if err = svc.Manual(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			if ran, err := svc.scheduler.RunDue(ctx); err != nil || !ran {
				t.Fatalf("backup ran=%v err=%v", ran, err)
			}
			snapshots, err := svc.ListSnapshots(ctx, source.ID)
			if err != nil || len(snapshots) != 1 {
				t.Fatalf("snapshots=%+v err=%v", snapshots, err)
			}
			snap := snapshots[0]
			if snap.NameEncoding != nameEncodingLongV1 {
				t.Fatalf("staging snapshot name encoding=%q", snap.NameEncoding)
			}
			assertLongFixtureSnapshot(t, ctx, svc, snap, fixture)
		})
	}
}

func TestRealSFTPLongNamesStaging(t *testing.T) {
	fixture := loadSMBLongFixture(t)
	requireIntegrationRestic(t)
	host := os.Getenv("BACKUPHUB_TEST_SFTP_HOST")
	path := os.Getenv("BACKUPHUB_TEST_SFTP_LONG_PATH")
	user := os.Getenv("BACKUPHUB_TEST_SFTP_USER")
	password := os.Getenv("BACKUPHUB_TEST_SFTP_PASSWORD")
	if host == "" || path == "" || user == "" || password == "" {
		t.Skip("no long-name SFTP fixture configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	svc := serviceFixture(t)
	source, err := svc.Create(ctx, CreateSource{Name: "Long SFTP staging", Kind: "sftp", Host: host, Path: path, Username: user, Password: password})
	if err != nil {
		t.Fatal(err)
	}
	job := createTestBackupJob(t, svc, ctx, source, PrimaryStorageID)
	if err = svc.Manual(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if ran, err := svc.scheduler.RunDue(ctx); err != nil || !ran {
		t.Fatalf("SFTP backup ran=%v err=%v", ran, err)
	}
	snapshots, err := svc.ListSnapshots(ctx, source.ID)
	if err != nil || len(snapshots) != 1 {
		t.Fatalf("snapshots=%+v err=%v", snapshots, err)
	}
	if snapshots[0].NameEncoding != nameEncodingLongV1 {
		t.Fatalf("SFTP staging snapshot name encoding=%q", snapshots[0].NameEncoding)
	}
	assertLongFixtureSnapshot(t, ctx, svc, snapshots[0], fixture)
}

func TestRealSFTPOrdinaryNamesUseRawEncoding(t *testing.T) {
	requireIntegrationRestic(t)
	host := os.Getenv("BACKUPHUB_TEST_SFTP_HOST")
	path := os.Getenv("BACKUPHUB_TEST_SFTP_ORDINARY_PATH")
	user := os.Getenv("BACKUPHUB_TEST_SFTP_USER")
	password := os.Getenv("BACKUPHUB_TEST_SFTP_PASSWORD")
	if host == "" || path == "" || user == "" || password == "" {
		t.Skip("no ordinary SFTP fixture configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	svc := serviceFixture(t)
	source, err := svc.Create(ctx, CreateSource{Name: "Ordinary SFTP staging", Kind: "sftp", Host: host, Path: path, Username: user, Password: password})
	if err != nil {
		t.Fatal(err)
	}
	job := createTestBackupJob(t, svc, ctx, source, PrimaryStorageID)
	if err = svc.Manual(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if ran, err := svc.scheduler.RunDue(ctx); err != nil || !ran {
		t.Fatalf("ordinary SFTP backup ran=%v err=%v", ran, err)
	}
	snapshots, err := svc.ListSnapshots(ctx, source.ID)
	if err != nil || len(snapshots) != 1 {
		t.Fatalf("snapshots=%+v err=%v", snapshots, err)
	}
	if snapshots[0].NameEncoding != nameEncodingNone {
		t.Fatalf("ordinary SFTP snapshot unexpectedly used encoding %q", snapshots[0].NameEncoding)
	}
	page, err := svc.BrowseSnapshot(ctx, snapshots[0].ID, ".", "", 0, 20)
	if err != nil || len(page.Files) != 1 || page.Files[0].Path != "ordinary.txt" {
		t.Fatalf("ordinary SFTP browse failed: %+v %v", page, err)
	}
}

func TestRealSMBLongNamesDirectMount(t *testing.T) {
	if os.Getenv("BACKUPHUB_TEST_MOUNT_HELPER") != "1" {
		t.Skip("requires isolated mount-helper fixture")
	}
	fixture := loadSMBLongFixture(t)
	requireIntegrationRestic(t)
	host := os.Getenv("BACKUPHUB_TEST_SMB_LONG_HOST")
	user, password := longFixtureUser()
	if host == "" || user == "" || password == "" {
		t.Skip("no long-name SMB mount fixture configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	svc := serviceFixture(t)
	source, err := svc.Create(ctx, CreateSource{Name: "Long SMB direct", Kind: "smb", Host: host, Share: "long", Path: "data", Username: user, Password: password, CaptureMode: captureMountFull})
	if err != nil {
		t.Fatal(err)
	}
	job := createTestBackupJob(t, svc, ctx, source, PrimaryStorageID)
	if err = svc.Manual(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if ran, err := svc.scheduler.RunDue(ctx); err != nil || !ran {
		t.Fatalf("direct backup ran=%v err=%v", ran, err)
	}
	snapshots, err := svc.ListSnapshots(ctx, source.ID)
	if err != nil || len(snapshots) != 1 {
		t.Fatalf("snapshots=%+v err=%v", snapshots, err)
	}
	snap := snapshots[0]
	if snap.NameEncoding != nameEncodingNone {
		t.Fatalf("direct snapshot must store raw names, encoding=%q", snap.NameEncoding)
	}
	assertLongFixtureSnapshot(t, ctx, svc, snap, fixture)

}

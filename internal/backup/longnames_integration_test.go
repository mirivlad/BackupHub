package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mirivlad/BackupHub/internal/catalog"
	"github.com/mirivlad/BackupHub/internal/vault"
)

func writeEncodedStagingTree(t *testing.T, root string, files map[string][]byte) {
	t.Helper()
	for logical, body := range files {
		physical, err := encodeLogicalRel(nameEncodingLongV1, logical)
		if err != nil {
			t.Fatalf("encode %q: %v", logical, err)
		}
		target := filepath.Join(root, filepath.FromSlash(physical))
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func insertEncodedTreeSnapshot(t *testing.T, ctx context.Context, svc *Service, repo *repository, repoID, id string, files map[string][]byte) (Snapshot, Source) {
	t.Helper()
	source, err := svc.Create(ctx, CreateSource{Name: "SMB long names " + id, Kind: "smb", Host: "long.invalid", Share: "fixture", Path: "data", Username: "fixture", Password: "fixture-only"})
	if err != nil {
		t.Fatal(err)
	}
	root := privateDir(t)
	writeEncodedStagingTree(t, root, files)
	native, err := repo.treeBackup(ctx, root, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.verifySnapshotEncoding(ctx, native, root, nameEncodingLongV1); err != nil {
		t.Fatal(err)
	}
	rec := portableRecord{
		ID: id, SourceID: source.ID, SourceName: source.Name, Kind: "smb", Root: root, ResticID: native,
		NameEncoding: nameEncodingLongV1, At: time.Now().UTC().Format(time.RFC3339Nano),
		DataVerified: true, Consistency: "best_effort", Fidelity: "content_and_timestamps",
	}
	marker, err := repo.commit(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := svc.catalog.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = insertCommittedTree(ctx, tx, repoID, marker, "", rec); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	snap, err := svc.Snapshot(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if snap.NameEncoding != nameEncodingLongV1 {
		t.Fatalf("name encoding not indexed: %+v", snap)
	}
	return snap, source
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readZipEntries(t *testing.T, data []byte) (map[string][]byte, string, map[string]string) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string][]byte{}
	var metadataName string
	var manifest struct {
		SHA256   map[string]string `json:"sha256"`
		Included []string          `json:"included"`
	}
	manifestName := ""
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, "backuphub-export-manifest") && strings.HasSuffix(f.Name, ".json") {
			manifestName = f.Name
			continue
		}
		reader, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		if _, exists := entries[f.Name]; exists {
			t.Fatalf("duplicate ZIP entry %q", f.Name)
		}
		entries[f.Name] = body
	}
	if manifestName == "" {
		t.Fatal("ZIP metadata manifest missing")
	}
	metadataName = manifestName
	zr2, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr2.File {
		if f.Name != manifestName {
			continue
		}
		reader, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		if err = json.NewDecoder(reader).Decode(&manifest); err != nil {
			t.Fatal(err)
		}
		_ = reader.Close()
	}
	return entries, metadataName, manifest.SHA256
}

type longEncodedFixture struct {
	svc                                                             *Service
	longDir, longFile, longRoot, sharedA, sharedB, exact255, marker string
	payloadLong, payloadNested                                      []byte
	files                                                           map[string][]byte
	snap                                                            Snapshot
	ctx                                                             context.Context
}

func setupLongEncodedFixture(t *testing.T) *longEncodedFixture {
	t.Helper()
	requireIntegrationRestic(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	svc, repo, repoID := fastServiceFixture(t)
	f := &longEncodedFixture{
		svc: svc, ctx: ctx,
		longDir:       strings.Repeat("я", 127) + ".dir",
		longFile:      strings.Repeat("ж", 127) + ".pdf",
		longRoot:      strings.Repeat("😀", 30) + "-" + strings.Repeat("а", 120) + ".bin",
		exact255:      strings.Repeat("x", 251) + ".txt",
		marker:        "~bh1.1.1.abc",
		payloadLong:   bytes.Repeat([]byte("long-unicode-content-"), 4096),
		payloadNested: []byte("nested long file payload"),
	}
	sharedPrefix := strings.Repeat("п", 100) // 200 bytes: both names share the first base64 chunk
	f.sharedA = sharedPrefix + strings.Repeat("а", 60) + ".txt"
	f.sharedB = sharedPrefix + strings.Repeat("б", 60) + ".txt"
	f.files = map[string][]byte{
		"normal/plain.txt":           []byte("plain"),
		f.longDir + "/" + f.longFile: f.payloadNested,
		f.longRoot:                   f.payloadLong,
		f.sharedA:                    []byte("shared prefix A"),
		f.sharedB:                    []byte("shared prefix B"),
		f.exact255:                   []byte("exact 255"),
		f.marker:                     []byte("literal reserved-prefix name"),
		"normal/another.txt":         []byte("another"),
	}
	physA, err := encodeLogicalRel(nameEncodingLongV1, f.sharedA)
	if err != nil {
		t.Fatal(err)
	}
	physB, err := encodeLogicalRel(nameEncodingLongV1, f.sharedB)
	if err != nil {
		t.Fatal(err)
	}
	if pathDir(physA) != pathDir(physB) {
		t.Fatalf("shared-prefix names did not share intermediate directory: %q vs %q", physA, physB)
	}
	f.snap, _ = insertEncodedTreeSnapshot(t, ctx, svc, repo, repoID, "long-snapshot-1", f.files)
	return f
}

func TestLongNamesEncodedSnapshotInventoryAndBrowse(t *testing.T) {
	t.Parallel()
	f := setupLongEncodedFixture(t)
	ctx := f.ctx
	filesPage, err := f.svc.Files(ctx, f.snap.ID)
	if err != nil {
		t.Fatal(err)
	}
	gotPaths := make([]string, 0, len(filesPage))
	for _, item := range filesPage {
		gotPaths = append(gotPaths, item.Path)
	}
	wantSet := map[string]bool{}
	for name := range f.files {
		wantSet[name] = true
		for dir := pathDir(name); dir != "."; dir = pathDir(dir) {
			wantSet[dir] = true
		}
	}
	wantPaths := make([]string, 0, len(wantSet))
	for name := range wantSet {
		wantPaths = append(wantPaths, name)
	}
	sort.Strings(wantPaths)
	if strings.Join(gotPaths, "\n") != strings.Join(wantPaths, "\n") {
		t.Fatalf("logical files mismatch\n got: %q\nwant: %q", gotPaths, wantPaths)
	}
	for _, item := range filesPage {
		if strings.HasPrefix(item.Path, longComponentPrefix) && item.Path != f.marker {
			t.Fatalf("synthetic staging name leaked into logical listing: %q", item.Path)
		}
	}
	rootPage, err := f.svc.BrowseSnapshot(ctx, f.snap.ID, ".", "", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	rootPaths := map[string]bool{}
	for _, item := range rootPage.Files {
		rootPaths[item.Path] = true
		if item.Path == f.longDir && item.Type != "dir" {
			t.Fatalf("long directory has wrong type: %+v", item)
		}
		if strings.HasPrefix(item.Path, longComponentPrefix) && item.Path != f.marker {
			t.Fatalf("synthetic staging name leaked into browser: %q", item.Path)
		}
	}
	for _, expected := range []string{f.longDir, f.longRoot, f.sharedA, f.sharedB, f.exact255, f.marker, "normal"} {
		if !rootPaths[expected] {
			t.Fatalf("root missing logical entry %q in %+v", expected, rootPage.Files)
		}
	}
	firstPage, err := f.svc.BrowseSnapshot(ctx, f.snap.ID, ".", "", 0, 2)
	if err != nil || len(firstPage.Files) != 2 || !firstPage.HasMore {
		t.Fatalf("root pagination: %+v %v", firstPage, err)
	}
	inner, err := f.svc.BrowseSnapshot(ctx, f.snap.ID, f.longDir, "", 0, 20)
	if err != nil || len(inner.Files) != 1 || inner.Files[0].Path != f.longDir+"/"+f.longFile || inner.Files[0].Name != f.longFile {
		t.Fatalf("long directory browse: %+v %v", inner, err)
	}
	var searchPaths []string
	for offset := 0; ; offset += 3 {
		page, err := f.svc.BrowseSnapshot(ctx, f.snap.ID, ".", "txt", offset, 3)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range page.Files {
			searchPaths = append(searchPaths, item.Path)
		}
		if !page.HasMore {
			break
		}
	}
	wantSearch := []string{"normal/another.txt", "normal/plain.txt", f.exact255, f.sharedA, f.sharedB}
	if strings.Join(searchPaths, "\n") != strings.Join(wantSearch, "\n") {
		t.Fatalf("logical search pagination mismatch\n got: %q\nwant: %q", searchPaths, wantSearch)
	}
}

func TestLongNamesEncodedSnapshotExport(t *testing.T) {
	t.Parallel()
	f := setupLongEncodedFixture(t)
	ctx := f.ctx
	recorder := httptest.NewRecorder()
	if err := f.svc.Download(ctx, f.snap.ID, []string{f.longRoot}, true, recorder); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(recorder.Body.Bytes(), f.payloadLong) {
		t.Fatal("single long file content changed")
	}
	if got := recorder.Header().Get("Content-Disposition"); !strings.Contains(got, "filename*=") || strings.Contains(got, longComponentPrefix) {
		t.Fatalf("download header %q", got)
	}
	for _, tc := range []struct {
		name  string
		paths []string
		want  []string
	}{
		{"single long root", []string{f.longRoot}, []string{f.longRoot}},
		{"long folder", []string{f.longDir}, []string{f.longDir + "/" + f.longFile}},
		{"whole snapshot", nil, []string{f.longRoot, f.longDir + "/" + f.longFile, f.sharedA, f.sharedB, f.exact255, f.marker, "normal/plain.txt", "normal/another.txt"}},
		{"shared prefix selection", []string{f.sharedA, f.sharedB}, []string{f.sharedA, f.sharedB}},
	} {
		t.Run("zip-"+tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			if err := f.svc.Download(ctx, f.snap.ID, tc.paths, false, response); err != nil {
				t.Fatal(err)
			}
			entries, _, hashes := readZipEntries(t, response.Body.Bytes())
			if len(entries) != len(tc.want) {
				t.Fatalf("entries=%v want=%v", keys(entries), tc.want)
			}
			for _, want := range tc.want {
				body, ok := entries[want]
				if !ok {
					t.Fatalf("missing ZIP entry %q in %v", want, keys(entries))
				}
				if want == f.longRoot && !bytes.Equal(body, f.payloadLong) {
					t.Fatal("long ZIP content mismatch")
				}
				if want == f.longDir+"/"+f.longFile && !bytes.Equal(body, f.payloadNested) {
					t.Fatal("nested long ZIP content mismatch")
				}
				if hashes[want] != sha256Hex(f.files[want]) {
					t.Fatalf("manifest SHA256 mismatch for %q: %q", want, hashes[want])
				}
			}
			for entry := range entries {
				if strings.HasPrefix(entry, longComponentPrefix) && entry != f.marker {
					t.Fatalf("synthetic name in ZIP: %q", entry)
				}
			}
		})
	}
}

func TestLongNamesEncodedSnapshotRestore(t *testing.T) {
	t.Parallel()
	f := setupLongEncodedFixture(t)
	ctx := f.ctx
	if _, err := f.svc.RestoreToNewDirectory(ctx, f.snap.ID, []string{f.longRoot}); !errors.Is(err, ErrRestoreNameTooLong) {
		t.Fatalf("expected ErrRestoreNameTooLong, got %v", err)
	}
	if !strings.Contains(ErrRestoreNameTooLong.Error(), "ZIP") || !strings.Contains(ErrRestoreNameTooLong.Error(), "NAME_MAX") {
		t.Fatalf("restore diagnostic lacks NAME_MAX or safe alternative: %q", ErrRestoreNameTooLong.Error())
	}
	var restoreState, restoreDetail string
	if err := f.svc.catalog.DB.QueryRowContext(ctx, `SELECT state,detail FROM restore_runs WHERE snapshot_id=? ORDER BY created_at DESC LIMIT 1`, f.snap.ID).Scan(&restoreState, &restoreDetail); err != nil {
		t.Fatal(err)
	}
	if restoreState != "failed" || !strings.Contains(restoreDetail, "ZIP") {
		t.Fatalf("restore journal lost explicit diagnostic: %s %q", restoreState, restoreDetail)
	}
	restoresDir := filepath.Join(f.svc.catalog.DataDir, "restores")
	if entries, readErr := os.ReadDir(restoresDir); readErr == nil && len(entries) != 0 {
		t.Fatalf("failed long-name restore left artifacts: %v", entries)
	}
	shortDest, err := f.svc.RestoreToNewDirectory(ctx, f.snap.ID, []string{"normal/plain.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(shortDest, "normal", "plain.txt")); err != nil || string(body) != "plain" {
		t.Fatalf("short restore failed: %q %v", body, err)
	}
	repo, err := f.svc.repositoryFor(ctx, f.snap.RepositoryID)
	if err != nil {
		t.Fatal(err)
	}
	checkFiles, checkBytes, err := f.svc.runRestoreCheck(ctx, repo, VerificationRun{ID: "long-check-1", SnapshotID: f.snap.ID, Selection: f.longDir + "/" + f.longFile}, func(float64) {})
	if err != nil || checkFiles != 1 || checkBytes != int64(len(f.payloadNested)) {
		t.Fatalf("explicit long restore check: files=%d bytes=%d err=%v", checkFiles, checkBytes, err)
	}
	if entries, readErr := os.ReadDir(f.svc.restoreCheckRoot()); readErr == nil && len(entries) != 0 {
		t.Fatalf("restore check left scratch data: %v", entries)
	}
}

func pathDir(value string) string {
	i := strings.LastIndexByte(value, '/')
	if i < 0 {
		return "."
	}
	return value[:i]
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func TestLegacyRawSnapshotWithReservedPrefixIsNotDecoded(t *testing.T) {
	t.Parallel()
	requireIntegrationRestic(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	svc := serviceFixture(t)
	root := privateDir(t)
	if err := os.MkdirAll(filepath.Join(root, "folder"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "folder", "~bh1.1.1.legacy"), []byte("legacy"), 0600); err != nil {
		t.Fatal(err)
	}
	source, err := svc.Create(ctx, CreateSource{Name: "Legacy local", Kind: "local", Path: root})
	if err != nil {
		t.Fatal(err)
	}
	job := createTestBackupJob(t, svc, ctx, source, PrimaryStorageID)
	if err = svc.Manual(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if ran, err := svc.scheduler.RunDue(ctx); err != nil || !ran {
		t.Fatalf("backup failed: %v %v", ran, err)
	}
	snaps, err := svc.ListSnapshots(ctx, source.ID)
	if err != nil || len(snaps) != 1 || snaps[0].NameEncoding != nameEncodingNone {
		t.Fatalf("legacy snapshot encoding: %+v %v", snaps, err)
	}
	page, err := svc.BrowseSnapshot(ctx, snaps[0].ID, "folder", "", 0, 20)
	if err != nil || len(page.Files) != 1 || page.Files[0].Path != "folder/~bh1.1.1.legacy" {
		t.Fatalf("legacy reserved-prefix path was altered: %+v %v", page, err)
	}
	recorder := httptest.NewRecorder()
	if err = svc.Download(ctx, snaps[0].ID, []string{"folder/~bh1.1.1.legacy"}, true, recorder); err != nil || recorder.Body.String() != "legacy" {
		t.Fatalf("legacy download: %v %q", err, recorder.Body.String())
	}
}

func TestLongNamesRecoveredFromPortableManifest(t *testing.T) {
	t.Parallel()
	requireIntegrationRestic(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	svc, repo, repoID := fastServiceFixture(t)
	longDir := strings.Repeat("ю", 130)
	longFile := strings.Repeat("ф", 130) + ".txt"
	body := []byte("recover long name from marker")
	files := map[string][]byte{longDir + "/" + longFile: body}
	snap, _ := insertEncodedTreeSnapshot(t, ctx, svc, repo, repoID, "long-recovery-1", files)

	repoPath := repo.path
	freshDir := privateDir(t)
	fresh, err := catalog.Open(freshDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	if err = vault.Initialize(fresh); err != nil {
		t.Fatal(err)
	}
	if _, err = fresh.DB.ExecContext(ctx, `INSERT INTO storage_repositories(id,display_name,path,mount_path,password_mode,created_at) VALUES(?,?,?,?,?,?)`,
		repoID, "Recovered fast repository", repoPath, "", NoPasswordMode, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	added, err := ReconcileRecoveryRepository(ctx, fresh, repoID)
	if err != nil || added != 1 {
		t.Fatalf("reconcile long snapshot added=%d err=%v", added, err)
	}
	freshVault, err := vault.Open(fresh)
	if err != nil {
		t.Fatal(err)
	}
	recovered := newFastServiceWithCatalog(t, fresh, freshVault)
	restored, err := recovered.Snapshot(ctx, snap.ID)
	if err != nil {
		t.Fatal(err)
	}
	if restored.NameEncoding != nameEncodingLongV1 {
		t.Fatalf("recovered encoding lost: %+v", restored)
	}
	page, err := recovered.BrowseSnapshot(ctx, snap.ID, longDir, "", 0, 20)
	if err != nil || len(page.Files) != 1 || page.Files[0].Path != longDir+"/"+longFile {
		t.Fatalf("recovered browse: %+v %v", page, err)
	}
	recorder := httptest.NewRecorder()
	if err = recovered.Download(ctx, snap.ID, []string{longDir + "/" + longFile}, true, recorder); err != nil || !bytes.Equal(recorder.Body.Bytes(), body) {
		t.Fatalf("recovered download: %v", err)
	}
	zipRecorder := httptest.NewRecorder()
	if err = recovered.Download(ctx, snap.ID, []string{longDir}, false, zipRecorder); err != nil {
		t.Fatal(err)
	}
	entries, _, hashes := readZipEntries(t, zipRecorder.Body.Bytes())
	if !bytes.Equal(entries[longDir+"/"+longFile], body) || hashes[longDir+"/"+longFile] != sha256Hex(body) {
		t.Fatalf("recovered ZIP mismatch: %v", keys(entries))
	}
	if _, err = recovered.RestoreToNewDirectory(ctx, snap.ID, []string{longDir + "/" + longFile}); !errors.Is(err, ErrRestoreNameTooLong) {
		t.Fatalf("recovered restore should give explicit diagnosis, got %v", err)
	}
	recoveredRepo, err := recovered.repositoryFor(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	checked, checkedBytes, err := recovered.runRestoreCheck(ctx, recoveredRepo, VerificationRun{ID: "recovered-long-check", SnapshotID: snap.ID, Selection: longDir + "/" + longFile}, func(float64) {})
	if err != nil || checked != 1 || checkedBytes != int64(len(body)) {
		t.Fatalf("recovered restore check: files=%d bytes=%d err=%v", checked, checkedBytes, err)
	}
}

func TestVerifySnapshotRawFallbackAcceptsValidLongAndUFFFDNames(t *testing.T) {
	t.Parallel()
	requireIntegrationRestic(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	svc, repo, _ := fastServiceFixture(t)
	source, err := svc.Create(ctx, CreateSource{Name: "Valid raw fallback", Kind: "smb", Host: "long.invalid", Share: "fixture", Path: "data", Username: "fixture", Password: "fixture-only"})
	if err != nil {
		t.Fatal(err)
	}
	root := privateDir(t)
	if err = os.Mkdir(filepath.Join(root, "a-\uFFFD"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, logical := range []string{
		strings.Repeat("я", 127) + ".pdf",
		"~bh1.1.1.abc",
		"~bh1.1.1.YWJj.pdf",
	} {
		physical, err := encodeLogicalRel(nameEncodingLongV1, logical)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(root, filepath.FromSlash(physical))
		if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(target, []byte(logical), 0600); err != nil {
			t.Fatal(err)
		}
	}
	native, err := repo.treeBackup(ctx, root, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.verifySnapshotEncoding(ctx, native, root, nameEncodingLongV1); err != nil {
		t.Fatalf("valid U+FFFD and encoded names were rejected: %v", err)
	}
}

func TestVerifySnapshotRawFallbackRejectsBrokenAndNonCanonicalChains(t *testing.T) {
	t.Parallel()
	requireIntegrationRestic(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	svc, repo, _ := fastServiceFixture(t)
	source, err := svc.Create(ctx, CreateSource{Name: "Broken raw fallback", Kind: "smb", Host: "long.invalid", Share: "fixture", Path: "data", Username: "fixture", Password: "fixture-only"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		make func(root string)
	}{
		{"incomplete file chain", func(root string) {
			if err := os.WriteFile(filepath.Join(root, "~bh1.1.2.YWJj"), []byte("broken"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"incomplete directory chain", func(root string) {
			if err := os.Mkdir(filepath.Join(root, "~bh1.1.2."+strings.Repeat("A", longChunkEncodedBytes)), 0700); err != nil {
				t.Fatal(err)
			}
		}},
		{"non-canonical short alias", func(root string) {
			if err := os.WriteFile(filepath.Join(root, "~bh1.1.1.YWJj"), []byte("alias"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"duplicate logical name collision", func(root string) {
			if err := os.WriteFile(filepath.Join(root, "abc"), []byte("plain"), 0600); err != nil {
				t.Fatal(err)
			}
			// ~bh1.1.1.YWJj is the canonical encoding of logical name "abc".
			if err := os.WriteFile(filepath.Join(root, "~bh1.1.1.YWJj"), []byte("colliding alias"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := privateDir(t)
			// Force the raw-tree fallback path used when restic ls is lossy.
			if err := os.Mkdir(filepath.Join(root, "a-\uFFFD"), 0700); err != nil {
				t.Fatal(err)
			}
			tc.make(root)
			native, err := repo.treeBackup(ctx, root, source.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err = repo.verifySnapshotEncoding(ctx, native, root, nameEncodingLongV1); err == nil {
				t.Fatal("invalid encoded snapshot falsely verified after raw-tree fallback")
			}
		})
	}
}

func TestVerifySnapshotRejectsBrokenLongNameEncoding(t *testing.T) {
	t.Parallel()
	requireIntegrationRestic(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	svc, repo, _ := fastServiceFixture(t)
	source, err := svc.Create(ctx, CreateSource{Name: "Broken encoded tree", Kind: "smb", Host: "long.invalid", Share: "fixture", Path: "data", Username: "fixture", Password: "fixture-only"})
	if err != nil {
		t.Fatal(err)
	}
	root := privateDir(t)
	if err = os.WriteFile(filepath.Join(root, "~bh1.1.2.YWJj"), []byte("broken chain"), 0600); err != nil {
		t.Fatal(err)
	}
	native, err := repo.treeBackup(ctx, root, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.verifySnapshotEncoding(ctx, native, root, nameEncodingLongV1); err == nil || !strings.Contains(err.Error(), "long-name") {
		t.Fatalf("broken synthetic tree was accepted: %v", err)
	}
	dirRoot := privateDir(t)
	if err = os.MkdirAll(filepath.Join(dirRoot, "~bh1.1.2.YWJj"), 0700); err != nil {
		t.Fatal(err)
	}
	native, err = repo.treeBackup(ctx, dirRoot, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.verifySnapshotEncoding(ctx, native, dirRoot, nameEncodingLongV1); err == nil || !strings.Contains(err.Error(), "long-name") {
		t.Fatalf("empty incomplete synthetic directory was accepted: %v", err)
	}
}

func TestValidRecoveryTreeRejectsUnknownNameEncoding(t *testing.T) {
	rec := portableRecord{
		Format: portableTreeFormat, ID: "id", SourceID: "source", SourceName: "name", Kind: "smb",
		Root: "/tmp/root", ResticID: strings.Repeat("a", 64), At: time.Now().UTC().Format(time.RFC3339Nano),
		DataVerified: true, Consistency: "best_effort", Fidelity: "content_and_timestamps", NameEncoding: "future-v9",
	}
	native := resticRecoverySnapshot{ID: rec.ResticID, Paths: []string{rec.Root}, Tags: []string{"bh-source-" + rec.SourceID}}
	if validRecoveryTree(rec.ID, rec, native) {
		t.Fatal("accepted unknown name encoding in portable manifest")
	}
	rec.NameEncoding = nameEncodingLongV1
	if !validRecoveryTree(rec.ID, rec, native) {
		t.Fatal("rejected supported name encoding")
	}
}

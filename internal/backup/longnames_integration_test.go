package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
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

func insertEncodedTreeSnapshot(t *testing.T, ctx context.Context, svc *Service, id string, files map[string][]byte) (Snapshot, Source) {
	t.Helper()
	source, err := svc.Create(ctx, CreateSource{Name: "SMB long names " + id, Kind: "smb", Host: "long.invalid", Share: "fixture", Path: "data", Username: "fixture", Password: "fixture-only"})
	if err != nil {
		t.Fatal(err)
	}
	root := privateDir(t)
	writeEncodedStagingTree(t, root, files)
	native, err := svc.repo.treeBackup(ctx, root, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.repo.verifySnapshotEncoding(ctx, native, root, nameEncodingLongV1); err != nil {
		t.Fatal(err)
	}
	rec := portableRecord{
		ID: id, SourceID: source.ID, SourceName: source.Name, Kind: "smb", Root: root, ResticID: native,
		NameEncoding: nameEncodingLongV1, At: time.Now().UTC().Format(time.RFC3339Nano),
		DataVerified: true, Consistency: "best_effort", Fidelity: "content_and_timestamps",
	}
	marker, err := svc.repo.commit(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := svc.catalog.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = insertCommittedTree(ctx, tx, PrimaryStorageID, marker, "", rec); err != nil {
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

func TestLongNamesEncodedSnapshotEndToEnd(t *testing.T) {
	t.Parallel()
	requireIntegrationRestic(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	svc := serviceFixture(t)

	longDir := strings.Repeat("я", 127) + ".dir"
	longFile := strings.Repeat("ж", 127) + ".pdf"
	longRoot := strings.Repeat("😀", 30) + "-" + strings.Repeat("а", 120) + ".bin"
	sharedPrefix := strings.Repeat("п", 100) // 200 bytes: both names share the first base64 chunk
	sharedA := sharedPrefix + strings.Repeat("а", 60) + ".txt"
	sharedB := sharedPrefix + strings.Repeat("б", 60) + ".txt"
	exact255 := strings.Repeat("x", 251) + ".txt"
	markerLiteral := "~bh1.1.1.abc"
	payloadLong := bytes.Repeat([]byte("long-unicode-content-"), 4096)
	payloadNested := []byte("nested long file payload")
	files := map[string][]byte{
		"normal/plain.txt":       []byte("plain"),
		longDir + "/" + longFile: payloadNested,
		longRoot:                 payloadLong,
		sharedA:                  []byte("shared prefix A"),
		sharedB:                  []byte("shared prefix B"),
		exact255:                 []byte("exact 255"),
		markerLiteral:            []byte("literal reserved-prefix name"),
		"normal/another.txt":     []byte("another"),
	}
	physA, err := encodeLogicalRel(nameEncodingLongV1, sharedA)
	if err != nil {
		t.Fatal(err)
	}
	physB, err := encodeLogicalRel(nameEncodingLongV1, sharedB)
	if err != nil {
		t.Fatal(err)
	}
	if pathDir(physA) != pathDir(physB) {
		t.Fatalf("shared-prefix names did not share intermediate directory: %q vs %q", physA, physB)
	}
	snap, _ := insertEncodedTreeSnapshot(t, ctx, svc, "long-snapshot-1", files)

	filesPage, err := svc.Files(ctx, snap.ID)
	if err != nil {
		t.Fatal(err)
	}
	gotPaths := make([]string, 0, len(filesPage))
	for _, f := range filesPage {
		gotPaths = append(gotPaths, f.Path)
	}
	wantSet := map[string]bool{}
	for name := range files {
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
	for _, f := range filesPage {
		if strings.HasPrefix(f.Path, longComponentPrefix) && f.Path != markerLiteral {
			t.Fatalf("synthetic staging name leaked into logical listing: %q", f.Path)
		}
	}

	rootPage, err := svc.BrowseSnapshot(ctx, snap.ID, ".", "", 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(rootPage.Files) != 2 || !rootPage.HasMore {
		t.Fatalf("root pagination: %+v", rootPage)
	}
	var allRoot []File
	for offset := 0; ; offset += 2 {
		page, err := svc.BrowseSnapshot(ctx, snap.ID, ".", "", offset, 2)
		if err != nil {
			t.Fatal(err)
		}
		allRoot = append(allRoot, page.Files...)
		if !page.HasMore {
			break
		}
	}
	var rootPaths []string
	for _, f := range allRoot {
		rootPaths = append(rootPaths, f.Path)
	}
	for _, expected := range []string{longDir, longRoot, sharedA, sharedB, exact255, markerLiteral, "normal"} {
		found := false
		for _, p := range rootPaths {
			if p == expected {
				found = true
			}
		}
		if !found {
			t.Fatalf("root missing logical entry %q in %q", expected, rootPaths)
		}
	}
	inner, err := svc.BrowseSnapshot(ctx, snap.ID, longDir, "", 0, 20)
	if err != nil || len(inner.Files) != 1 || inner.Files[0].Path != longDir+"/"+longFile || inner.Files[0].Name != longFile {
		t.Fatalf("long directory browse: %+v %v", inner, err)
	}
	dirs, err := svc.BrowseFolders(ctx, snap.ID, ".", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	onlyDirs := false
	for _, d := range dirs.Files {
		if d.Type != "dir" {
			t.Fatalf("folders mode returned %+v", d)
		}
		if d.Path == longDir {
			onlyDirs = true
		}
	}
	if !onlyDirs {
		t.Fatalf("long directory missing from folder tree: %+v", dirs)
	}
	search, err := svc.BrowseSnapshot(ctx, snap.ID, ".", "pdf", 0, 20)
	if err != nil || len(search.Files) != 1 || search.Files[0].Path != longDir+"/"+longFile {
		t.Fatalf("search long file: %+v %v", search, err)
	}
	// Search pagination is ordered by logical path and crosses normal/encoded entries.
	var searchPaths []string
	for offset := 0; ; offset += 2 {
		page, err := svc.BrowseSnapshot(ctx, snap.ID, ".", "txt", offset, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range page.Files {
			searchPaths = append(searchPaths, f.Path)
		}
		if !page.HasMore {
			break
		}
	}
	wantSearch := []string{"normal/another.txt", "normal/plain.txt", exact255, sharedA, sharedB}
	if strings.Join(searchPaths, "\n") != strings.Join(wantSearch, "\n") {
		t.Fatalf("logical search pagination mismatch\n got: %q\nwant: %q", searchPaths, wantSearch)
	}

	// Single raw download keeps the original long name and exact bytes.
	recorder := httptest.NewRecorder()
	if err = svc.Download(ctx, snap.ID, []string{longRoot}, true, recorder); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(recorder.Body.Bytes(), payloadLong) {
		t.Fatal("single long file content changed")
	}
	if got := recorder.Header().Get("Content-Disposition"); !strings.Contains(got, "filename*=") {
		t.Fatalf("long Unicode filename missing RFC 5987 header: %q", got)
	}
	if got := recorder.Header().Get("Content-Disposition"); strings.Contains(got, longComponentPrefix) {
		t.Fatalf("encoded staging name leaked into download header: %q", got)
	}

	// ZIP of one long root file, one long nested file, one folder and the whole snapshot.
	for _, tc := range []struct {
		name   string
		paths  []string
		want   []string
		absent []string
	}{
		{"single long root", []string{longRoot}, []string{longRoot}, []string{markerLiteral}},
		{"single long nested", []string{longDir + "/" + longFile}, []string{longDir + "/" + longFile}, []string{longRoot}},
		{"long folder", []string{longDir}, []string{longDir + "/" + longFile}, []string{longRoot}},
		{"whole snapshot", nil, []string{longRoot, longDir + "/" + longFile, sharedA, sharedB, exact255, markerLiteral, "normal/plain.txt", "normal/another.txt"}, nil},
		{"shared prefix selection", []string{sharedA, sharedB}, []string{sharedA, sharedB}, []string{markerLiteral}},
		{"disjoint selection", []string{longRoot, "normal/plain.txt"}, []string{longRoot, "normal/plain.txt"}, []string{markerLiteral}},
	} {
		t.Run("zip-"+tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			if err := svc.Download(ctx, snap.ID, tc.paths, false, response); err != nil {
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
				if body == nil {
					t.Fatal("nil body")
				}
				if tc.want[0] == longRoot && want == longRoot && !bytes.Equal(body, payloadLong) {
					t.Fatal("long ZIP content mismatch")
				}
				if want == longDir+"/"+longFile && !bytes.Equal(body, payloadNested) {
					t.Fatal("nested long ZIP content mismatch")
				}
				if hashes[want] != sha256Hex(files[want]) {
					t.Fatalf("manifest SHA256 mismatch for %q: %q", want, hashes[want])
				}
			}
			for entry := range entries {
				if strings.HasPrefix(entry, longComponentPrefix) && entry != markerLiteral {
					t.Fatalf("synthetic name in ZIP: %q", entry)
				}
			}
		})
	}

	// Explicit long selection cannot be created on the ext4 test filesystem:
	// fail explicitly with a safe ZIP alternative and remove partial output.
	if _, err = svc.RestoreToNewDirectory(ctx, snap.ID, []string{longRoot}); !errors.Is(err, ErrRestoreNameTooLong) {
		t.Fatalf("expected ErrRestoreNameTooLong, got %v", err)
	}
	if !strings.Contains(ErrRestoreNameTooLong.Error(), "ZIP") || !strings.Contains(ErrRestoreNameTooLong.Error(), "NAME_MAX") {
		t.Fatalf("restore diagnostic lacks NAME_MAX or safe alternative: %q", ErrRestoreNameTooLong.Error())
	}
	var restoreState, restoreDetail string
	if err = svc.catalog.DB.QueryRowContext(ctx, `SELECT state,detail FROM restore_runs WHERE snapshot_id=? ORDER BY created_at DESC LIMIT 1`, snap.ID).Scan(&restoreState, &restoreDetail); err != nil {
		t.Fatal(err)
	}
	if restoreState != "failed" || !strings.Contains(restoreDetail, "ZIP") {
		t.Fatalf("restore journal lost explicit diagnostic: %s %q", restoreState, restoreDetail)
	}
	restoresDir := filepath.Join(svc.catalog.DataDir, "restores")
	if entries, readErr := os.ReadDir(restoresDir); readErr == nil && len(entries) != 0 {
		t.Fatalf("failed long-name restore left artifacts: %v", entries)
	}
	// A compatible short selection still restores normally.
	shortDest, err := svc.RestoreToNewDirectory(ctx, snap.ID, []string{"normal/plain.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(shortDest, "normal", "plain.txt")); err != nil || string(body) != "plain" {
		t.Fatalf("short restore failed: %q %v", body, err)
	}

	// Restore verification uses a private safe scratch path for long names,
	// while matching the user-visible logical selection.
	repo, err := svc.repositoryFor(ctx, PrimaryStorageID)
	if err != nil {
		t.Fatal(err)
	}
	checkFiles, checkBytes, err := svc.runRestoreCheck(ctx, repo, VerificationRun{ID: "long-check-1", SnapshotID: snap.ID, Selection: longDir + "/" + longFile}, func(float64) {})
	if err != nil || checkFiles != 1 || checkBytes != int64(len(payloadNested)) {
		t.Fatalf("explicit long restore check: files=%d bytes=%d err=%v", checkFiles, checkBytes, err)
	}
	// Auto sampling a snapshot containing only a long file also succeeds.
	onlyLongSnap, _ := insertEncodedTreeSnapshot(t, ctx, svc, "long-snapshot-only", map[string][]byte{longRoot: payloadLong})
	checkFiles, checkBytes, err = svc.runRestoreCheck(ctx, repo, VerificationRun{ID: "long-check-2", SnapshotID: onlyLongSnap.ID}, func(float64) {})
	if err != nil || checkFiles != 1 || checkBytes != int64(len(payloadLong)) {
		t.Fatalf("automatic long restore check: files=%d bytes=%d err=%v", checkFiles, checkBytes, err)
	}
	if entries, readErr := os.ReadDir(svc.restoreCheckRoot()); readErr == nil && len(entries) != 0 {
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
	svc := serviceFixture(t)
	longDir := strings.Repeat("ю", 130)
	longFile := strings.Repeat("ф", 130) + ".txt"
	body := []byte("recover long name from marker")
	files := map[string][]byte{longDir + "/" + longFile: body}
	snap, _ := insertEncodedTreeSnapshot(t, ctx, svc, "long-recovery-1", files)

	repoPath := svc.repo.path
	freshDir := privateDir(t)
	fresh, err := catalog.Open(freshDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	if err = vault.Initialize(fresh); err != nil {
		t.Fatal(err)
	}
	keyData, err := os.ReadFile(filepath.Join(svc.catalog.DataDir, "restic.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(freshDir, "restic.key"), keyData, 0600); err != nil {
		t.Fatal(err)
	}
	if err = ensurePrimaryStorage(ctx, fresh, repoPath); err != nil {
		t.Fatal(err)
	}
	added, err := ReconcileRecoveryRepository(ctx, fresh, PrimaryStorageID)
	if err != nil || added != 1 {
		t.Fatalf("reconcile long snapshot added=%d err=%v", added, err)
	}
	freshVault, err := vault.Open(fresh)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := New(ctx, fresh, freshVault, "", "")
	if err != nil {
		t.Fatal(err)
	}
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
	recoveredRepo, err := recovered.repositoryFor(ctx, PrimaryStorageID)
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
	svc := serviceFixture(t)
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
	native, err := svc.repo.treeBackup(ctx, root, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.repo.verifySnapshotEncoding(ctx, native, root, nameEncodingLongV1); err != nil {
		t.Fatalf("valid U+FFFD and encoded names were rejected: %v", err)
	}
}

func TestVerifySnapshotRawFallbackRejectsBrokenAndNonCanonicalChains(t *testing.T) {
	t.Parallel()
	requireIntegrationRestic(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	svc := serviceFixture(t)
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
		{"non-canonical long alias", func(root string) {
			// A chain that decodes to a valid long name but uses a different
			// canonical chunk split must be rejected even in raw fallback.
			name := strings.Repeat("я", 127) + ".pdf"
			encoded := base64RawURLForTest(name)
			if len(encoded) <= longChunkEncodedBytes {
				t.Fatal("fixture name unexpectedly short")
			}
			// Encode the same bytes with a nonstandard split into three chunks.
			cut := len(encoded) / 3
			alias := filepath.Join("~bh1.1.3."+encoded[:cut], "~bh1.2.3."+encoded[cut:2*cut], "~bh1.3.3."+encoded[2*cut:])
			target := filepath.Join(root, alias)
			if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte("alias"), 0600); err != nil {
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
			native, err := svc.repo.treeBackup(ctx, root, source.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err = svc.repo.verifySnapshotEncoding(ctx, native, root, nameEncodingLongV1); err == nil {
				t.Fatal("invalid encoded snapshot falsely verified after raw-tree fallback")
			}
		})
	}
}

func base64RawURLForTest(value string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(value))
}

func TestVerifySnapshotRejectsBrokenLongNameEncoding(t *testing.T) {
	t.Parallel()
	requireIntegrationRestic(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	svc := serviceFixture(t)
	source, err := svc.Create(ctx, CreateSource{Name: "Broken encoded tree", Kind: "smb", Host: "long.invalid", Share: "fixture", Path: "data", Username: "fixture", Password: "fixture-only"})
	if err != nil {
		t.Fatal(err)
	}
	root := privateDir(t)
	if err = os.WriteFile(filepath.Join(root, "~bh1.1.2.YWJj"), []byte("broken chain"), 0600); err != nil {
		t.Fatal(err)
	}
	native, err := svc.repo.treeBackup(ctx, root, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.repo.verifySnapshotEncoding(ctx, native, root, nameEncodingLongV1); err == nil || !strings.Contains(err.Error(), "long-name") {
		t.Fatalf("broken synthetic tree was accepted: %v", err)
	}
	dirRoot := privateDir(t)
	if err = os.MkdirAll(filepath.Join(dirRoot, "~bh1.1.2.YWJj"), 0700); err != nil {
		t.Fatal(err)
	}
	native, err = svc.repo.treeBackup(ctx, dirRoot, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.repo.verifySnapshotEncoding(ctx, native, dirRoot, nameEncodingLongV1); err == nil || !strings.Contains(err.Error(), "long-name") {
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

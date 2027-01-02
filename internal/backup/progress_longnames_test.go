package backup

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mirivlad/BackupHub/internal/domain"
)

func TestCombinedProgressLongNamePathsDecodeAndSkipSyntheticChains(t *testing.T) {
	root := "/tmp/staging"
	logicalFile := "deep/" + strings.Repeat("я", 127) + ".pdf"
	physicalFile, err := encodeLogicalRel(nameEncodingLongV1, logicalFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := safeResticPath(root, filepath.Join(root, filepath.FromSlash(physicalFile)), nameEncodingLongV1); got != logicalFile {
		t.Fatalf("decoded source path = %q, want %q", got, logicalFile)
	}
	parts := strings.Split(physicalFile, "/")
	partialChain := strings.Join(parts[:2], "/")
	if got := safeResticRelPath(partialChain, nameEncodingLongV1); got != "" {
		t.Fatalf("synthetic partial chain surfaced as progress path: %q", got)
	}
	if strings.Contains(safeResticPath(root, filepath.Join(root, filepath.FromSlash(parts[0]), parts[1]), nameEncodingLongV1), "~bh1.") {
		t.Fatal("internal long-name encoding leaked into progress path")
	}
	logicalDir := "outer/" + strings.Repeat("ж", 127) + ".dir"
	physicalDir, err := encodeLogicalRel(nameEncodingLongV1, logicalDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := safeResticRelPath(physicalDir, nameEncodingLongV1); got != logicalDir {
		t.Fatalf("decoded directory path = %q, want %q", got, logicalDir)
	}
	// Verify archive paths are relative to the snapshot root, not the host
	// staging directory, and still decode to the logical name.
	archivePath := "/" + physicalFile
	if got := safeResticRelPath(strings.TrimPrefix(archivePath, "/"), nameEncodingLongV1); got != logicalFile {
		t.Fatalf("decoded verify path = %q, want %q", got, logicalFile)
	}
	if got := safeResticPath(root, filepath.Join(root, "sub", "файл"), nameEncodingNone); got != "sub/файл" {
		t.Fatalf("ordinary relative path lost: %q", got)
	}
}

func TestProgressVerifyLongNamesRecordLogicalPathAndTotals(t *testing.T) {
	requireIntegrationRestic(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	svc, repo, _ := fastServiceFixture(t)
	source, err := svc.Create(ctx, CreateSource{Name: "Progress long verify", Kind: "smb", Host: "long.invalid", Share: "fixture", Path: "data", Username: "fixture", Password: "fixture-only"})
	if err != nil {
		t.Fatal(err)
	}
	root := privateDir(t)
	longName := "nested/" + strings.Repeat("я", 127) + ".pdf"
	body := []byte("long-name verify progress fixture")
	writeEncodedStagingTree(t, root, map[string][]byte{longName: body})
	native, err := repo.treeBackup(ctx, root, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	var last domain.BackupProgress
	tracker := newProgressTrackerAt(func(progress domain.BackupProgress) { last = progress }, time.Now)
	progressCtx := context.WithValue(ctx, attemptProgressKey{}, tracker)
	noteProgressSource(progressCtx, "smb", "staging")
	noteReadSkipped(progressCtx, "direct")
	notePhaseStart(progressCtx, "verify", "Проверка данных снимка")
	if err = repo.verifySnapshotEncoding(progressCtx, native, root, nameEncodingLongV1); err != nil {
		t.Fatal(err)
	}
	notePhaseDone(progressCtx, "verify", "")
	tracker.finish(nil, false)
	verify := phaseByKey(last, "verify")
	if verify.State != domain.ProgressDone || verify.Bytes != uint64(len(body)) || verify.Files == 0 ||
		verify.TotalBytes == nil || *verify.TotalBytes != uint64(len(body)) || verify.TotalFiles == nil || *verify.TotalFiles == 0 {
		t.Fatalf("verify progress totals missing: %+v", verify)
	}
	if !strings.HasPrefix(verify.CurrentPath, "nested/") || verify.CurrentPath != longName {
		t.Fatalf("verify progress path = %q, want logical %q", verify.CurrentPath, longName)
	}
	if strings.Contains(verify.CurrentPath, "~bh1.") {
		t.Fatalf("verify progress leaked synthetic long-name path: %q", verify.CurrentPath)
	}
}

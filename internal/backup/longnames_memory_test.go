package backup

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSnapshotNameIndexNormalEntriesUseNoMemory(t *testing.T) {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	index := &snapshotIndex{nameRoot: "/staging", nameEncoding: nameEncodingLongV1}
	defer index.closeStandaloneNameStore()
	for n := 0; n < 100000; n++ {
		entryPath := fmt.Sprintf("/staging/share/folder-%05d/normal-file-%09d.txt", n/10, n)
		if err := index.validateEncodedEntry(treeEntry{Path: entryPath, Type: "file"}); err != nil {
			t.Fatal(err)
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	delta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("normal entries=100000 logicalNames=%d resolvedPrefixes=%d retained heap delta=%.2f MiB",
		len(index.logicalNames), len(index.resolvedNamePrefixes), float64(delta)/(1<<20))
	if len(index.logicalNames) != 0 || len(index.resolvedNamePrefixes) != 0 {
		t.Fatalf("in-memory path maps were populated: logical=%d resolved=%d", len(index.logicalNames), len(index.resolvedNamePrefixes))
	}
	if delta > 4<<20 {
		t.Fatalf("normal entries retained too much heap: %.2f MiB", float64(delta)/(1<<20))
	}
}

func TestSnapshotNameIndexUsesDiskStateForLargeVolume(t *testing.T) {
	ctx := context.Background()
	repo := &repository{passwordFile: filepath.Join(t.TempDir(), "restic.key")}
	err := repo.withSnapshotIndex(ctx, func(index *snapshotIndex) error {
		index.nameRoot = "/staging"
		index.nameEncoding = nameEncodingLongV1
		index.ctx = ctx
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for n := 0; n < 100000; n++ {
			entryPath := fmt.Sprintf("/staging/share/folder-%05d/normal-file-%09d.txt", n/10, n)
			if err := index.validateEncodedEntry(treeEntry{Path: entryPath, Type: "file"}); err != nil {
				return err
			}
		}
		longNames := 1000
		firstPart := ""
		for n := 0; n < longNames; n++ {
			logical := fmt.Sprintf("%s-%04d.pdf", strings.Repeat("я", 127), n)
			if n == 0 {
				parts, err := encodeLongComponent(logical)
				if err != nil {
					return err
				}
				firstPart = parts[0]
				if err := index.validateEncodedEntry(treeEntry{Path: "/staging/share/" + firstPart, Type: "dir"}); err != nil {
					return err
				}
			}
			physical, err := encodeLogicalRel(nameEncodingLongV1, "share/"+logical)
			if err != nil {
				return err
			}
			if err := index.validateEncodedEntry(treeEntry{Path: "/staging/" + physical, Type: "file"}); err != nil {
				return err
			}
		}
		if err := index.finalizeNameValidation(ctx); err != nil {
			return err
		}
		var logicalRows, prefixRows int
		if err := index.tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM name_logical").Scan(&logicalRows); err != nil {
			return err
		}
		if err := index.tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM name_prefixes").Scan(&prefixRows); err != nil {
			return err
		}
		runtime.GC()
		runtime.ReadMemStats(&after)
		delta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
		t.Logf("normal=100000 long=%d nameLogicalRows=%d prefixRows=%d retained heap delta=%.2f MiB",
			longNames, logicalRows, prefixRows, float64(delta)/(1<<20))
		if logicalRows != 100000+longNames || prefixRows == 0 {
			t.Fatalf("disk name state missing: logical=%d prefixes=%d", logicalRows, prefixRows)
		}
		if delta > 16<<20 {
			t.Fatalf("disk-backed index retained too much heap: %.2f MiB", float64(delta)/(1<<20))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

package backup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestBrowsePageCollectorHeapMemoryAndPagination(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	collector, err := newBrowsePageCollector(state, 0, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	const total = 200000
	for n := 0; n < total; n++ {
		index := (n * 7919) % total
		path := fmt.Sprintf("dir/file-%09d.txt", index)
		if err = collector.Add(ctx, File{Path: path, Name: filepath.Base(path), Type: "file", Size: uint64(index), Modified: time.Unix(int64(index), 0).UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	delta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("heap collector entries=%d retained=%d retained heap delta=%.2f MiB", total, len(collector.items), float64(delta)/(1<<20))
	if len(collector.items) > collector.capacity {
		t.Fatalf("collector kept too many entries: %d > %d", len(collector.items), collector.capacity)
	}
	if delta > 4<<20 {
		t.Fatalf("heap collector retained too much memory: %.2f MiB", float64(delta)/(1<<20))
	}
	files, hasMore, err := collector.Page(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !hasMore || len(files) != 30 {
		t.Fatalf("page result files=%d hasMore=%v", len(files), hasMore)
	}
	for i, file := range files {
		want := fmt.Sprintf("dir/file-%09d.txt", i)
		if file.Path != want {
			t.Fatalf("page item %d = %q want %q", i, file.Path, want)
		}
	}
}

func TestBrowsePageCollectorDiskPaginationAndCleanup(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	collector, err := newBrowsePageCollector(state, 4990, 30)
	if err != nil {
		t.Fatal(err)
	}
	if collector.disk == nil {
		t.Fatal("large offset did not select disk-backed collector")
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	const total = 5000
	for n := 0; n < total; n++ {
		index := (n * 3571) % total
		path := fmt.Sprintf("dir/file-%09d.txt", index)
		if err = collector.Add(ctx, File{Path: path, Name: filepath.Base(path), Type: "file", Size: uint64(index), Modified: time.Unix(int64(index), 0).UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	delta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("disk collector entries=%d retained heap delta=%.2f MiB", total, float64(delta)/(1<<20))
	if delta > 16<<20 {
		t.Fatalf("disk collector retained too much heap: %.2f MiB", float64(delta)/(1<<20))
	}
	files, hasMore, err := collector.Page(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if hasMore || len(files) != 10 {
		t.Fatalf("last page files=%d hasMore=%v", len(files), hasMore)
	}
	for i, file := range files {
		want := fmt.Sprintf("dir/file-%09d.txt", 4990+i)
		if file.Path != want {
			t.Fatalf("disk page item %d = %q want %q", i, file.Path, want)
		}
	}
	storeDir := collector.disk.dir
	if _, err = os.Stat(storeDir); err != nil {
		t.Fatalf("disk store not created: %v", err)
	}
	if err = collector.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(storeDir); !os.IsNotExist(err) {
		t.Fatalf("disk store not cleaned up: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(storeDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("browse temp root not empty after cleanup: %v", entries)
	}
}

func TestEncodedSearchStreamingBoundedMemoryAndLogicalOrder(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	collector, err := newBrowsePageCollector(state, 1990, 20)
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	snap := Snapshot{Root: "/staging", NameEncoding: nameEncodingLongV1}
	normalCount := 2000
	longCount := 20
	normalPath := func(i int) string { return fmt.Sprintf("normal-match-%06d.txt", i) }
	longName := func(i int) string { return fmt.Sprintf("%s-%03d-match.txt", strings.Repeat("я", 127), i) }
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err = collectEncodedSearchWalk(ctx, func(visit func(treeEntry) error) error {
		// Deliberately mix physical ordering: long encoded entries interleave
		// normal files, while logical sorting places all ASCII normals first.
		for i := 0; i < normalCount; i++ {
			if i < longCount {
				physical, err := encodeLogicalRel(nameEncodingLongV1, longName((i*7)%longCount))
				if err != nil {
					return err
				}
				if err = visit(treeEntry{Path: "/staging/" + physical, Type: "file", Size: uint64(i), MTime: time.Unix(int64(i), 0).UTC()}); err != nil {
					return err
				}
			}
			if err = visit(treeEntry{Path: "/staging/" + normalPath(i), Type: "file", Size: uint64(i), MTime: time.Unix(int64(i), 0).UTC()}); err != nil {
				return err
			}
		}
		return nil
	}, snap, "match", false, collector)
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	delta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("search stream entries=%d retained=%d retained heap delta=%.2f MiB", normalCount+longCount, len(collector.items), float64(delta)/(1<<20))
	if delta > 4<<20 {
		t.Fatalf("streaming search retained too much heap: %.2f MiB", float64(delta)/(1<<20))
	}
	files, hasMore, err := collector.Page(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !hasMore || len(files) != 20 {
		t.Fatalf("search page files=%d hasMore=%v", len(files), hasMore)
	}
	for i := 0; i < 10; i++ {
		want := normalPath(1990 + i)
		if files[i].Path != want {
			t.Fatalf("search page normal item %d = %q want %q", i, files[i].Path, want)
		}
	}
	for i := 0; i < 10; i++ {
		want := longName(i)
		if files[10+i].Path != want {
			t.Fatalf("search page long item %d = %q want %q", i, files[10+i].Path, want)
		}
	}
}

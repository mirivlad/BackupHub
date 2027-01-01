package backup

import (
	"bufio"
	"container/heap"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

const browseDiskThreshold = 4096

type browsePageCollector struct {
	offset, limit, capacity int
	items                   browseFileMaxHeap
	disk                    *browseDiskStore
}

type browseFileMaxHeap []File

func (h browseFileMaxHeap) Len() int           { return len(h) }
func (h browseFileMaxHeap) Less(i, j int) bool { return h[i].Path > h[j].Path }
func (h browseFileMaxHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *browseFileMaxHeap) Push(x any)        { *h = append(*h, x.(File)) }
func (h *browseFileMaxHeap) Pop() any {
	old := *h
	n := len(old)
	value := old[n-1]
	*h = old[:n-1]
	return value
}

func newBrowsePageCollector(stateDir string, offset, limit int) (*browsePageCollector, error) {
	if offset < 0 || limit < 1 {
		return nil, errors.New("invalid browse pagination")
	}
	capture := &browsePageCollector{offset: offset, limit: limit, capacity: offset + limit + 1}
	if capture.capacity > browseDiskThreshold {
		store, err := newBrowseDiskStore(stateDir)
		if err != nil {
			return nil, err
		}
		capture.disk = store
	}
	return capture, nil
}

func (c *browsePageCollector) Add(ctx context.Context, file File) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.disk != nil {
		return c.disk.Add(ctx, file)
	}
	if len(c.items) < c.capacity {
		heap.Push(&c.items, file)
		return nil
	}
	if file.Path < c.items[0].Path {
		c.items[0] = file
		heap.Fix(&c.items, 0)
	}
	return nil
}

func (c *browsePageCollector) Page(ctx context.Context) ([]File, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if c.disk != nil {
		return c.disk.Page(ctx, c.offset, c.limit)
	}
	sort.Slice(c.items, func(i, j int) bool { return c.items[i].Path < c.items[j].Path })
	if c.offset >= len(c.items) {
		return []File{}, false, nil
	}
	end := min(len(c.items), c.offset+c.limit)
	hasMore := len(c.items) > c.offset+c.limit
	result := append([]File(nil), c.items[c.offset:end]...)
	return result, hasMore, nil
}

func (c *browsePageCollector) Close() error {
	if c.disk != nil {
		return c.disk.Close()
	}
	c.items = nil
	return nil
}

type browseDiskStore struct {
	dir    string
	db     *sql.DB
	tx     *sql.Tx
	insert *sql.Stmt
}

func newBrowseDiskStore(stateDir string) (*browseDiskStore, error) {
	root := ""
	if stateDir != "" {
		root = filepath.Join(stateDir, "snapshot-checks")
		if err := privateRestoreRoot(root); err != nil {
			return nil, err
		}
	}
	dir, err := os.MkdirTemp(root, "browse-")
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, "browse.db")}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	db.SetMaxOpenConns(1)
	cleanup := func() {
		_ = db.Close()
		_ = os.RemoveAll(dir)
	}
	for _, statement := range []string{
		"PRAGMA cache_size=-2048",
		"PRAGMA journal_mode=OFF", "PRAGMA synchronous=OFF", "PRAGMA temp_store=FILE",
		`CREATE TABLE items(path BLOB PRIMARY KEY, name BLOB NOT NULL, kind TEXT NOT NULL, size TEXT NOT NULL, mtime TEXT NOT NULL) WITHOUT ROWID`,
	} {
		if _, err = db.ExecContext(context.Background(), statement); err != nil {
			cleanup()
			return nil, err
		}
	}
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		cleanup()
		return nil, err
	}
	insert, err := tx.PrepareContext(context.Background(), `INSERT OR IGNORE INTO items(path,name,kind,size,mtime) VALUES(?,?,?,?,?)`)
	if err != nil {
		_ = tx.Rollback()
		cleanup()
		return nil, err
	}
	return &browseDiskStore{dir: dir, db: db, tx: tx, insert: insert}, nil
}

func (s *browseDiskStore) Add(ctx context.Context, file File) error {
	result, err := s.insert.ExecContext(ctx, []byte(file.Path), []byte(file.Name), file.Type,
		strconv.FormatUint(file.Size, 10), file.Modified.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return fmt.Errorf("duplicate logical path %q", file.Path)
	}
	return nil
}

func (s *browseDiskStore) Page(ctx context.Context, offset, limit int) ([]File, bool, error) {
	rows, err := s.tx.QueryContext(ctx, `SELECT path,name,kind,size,mtime FROM items ORDER BY path LIMIT ? OFFSET ?`, limit+1, offset)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	files := make([]File, 0, limit+1)
	for rows.Next() {
		var path, name []byte
		var kind, size, mtime string
		if err = rows.Scan(&path, &name, &kind, &size, &mtime); err != nil {
			return nil, false, err
		}
		parsedSize, err := strconv.ParseUint(size, 10, 64)
		if err != nil {
			return nil, false, fmt.Errorf("decode browse size: %w", err)
		}
		modified, err := time.Parse(time.RFC3339Nano, mtime)
		if err != nil {
			return nil, false, fmt.Errorf("decode browse mtime: %w", err)
		}
		files = append(files, File{Path: string(path), Name: string(name), Type: kind, Size: parsedSize, Modified: modified})
	}
	if err = rows.Err(); err != nil {
		return nil, false, err
	}
	hasMore := len(files) > limit
	if hasMore {
		files = files[:limit]
	}
	return files, hasMore, nil
}

func (s *browseDiskStore) Close() error {
	var err error
	if s.insert != nil {
		err = errors.Join(err, s.insert.Close())
	}
	if s.tx != nil {
		err = errors.Join(err, s.tx.Rollback())
	}
	if s.db != nil {
		err = errors.Join(err, s.db.Close())
	}
	if s.dir != "" {
		err = errors.Join(err, os.RemoveAll(s.dir))
	}
	return err
}

type browsePendingEntry struct {
	Path  string `json:"path"`
	Rel   string `json:"rel"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Size  uint64 `json:"size"`
	MTime string `json:"mtime"`
}

// browsePendingQueue keeps synthetic long-name directories on disk while
// resolving them sequentially, avoiding both RAM growth and concurrent Restic
// readers on the same repository.
type browsePendingQueue struct {
	path                 string
	file                 *os.File
	readOffset, writeOff int64
}

func newBrowsePendingQueue(stateDir string) (*browsePendingQueue, error) {
	root := ""
	if stateDir != "" {
		root = filepath.Join(stateDir, "snapshot-checks")
		if err := privateRestoreRoot(root); err != nil {
			return nil, err
		}
	}
	file, err := os.CreateTemp(root, "browse-pending-")
	if err != nil {
		return nil, err
	}
	return &browsePendingQueue{path: file.Name(), file: file}, nil
}

func (q *browsePendingQueue) Push(entry physicalTreeEntry) error {
	data, err := json.Marshal(browsePendingEntry{
		Path: entry.Path, Rel: entry.Rel, Name: entry.Name, Type: entry.Type, Size: entry.Size,
		MTime: entry.MTime.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if _, err = q.file.WriteAt(data, q.writeOff); err != nil {
		return err
	}
	q.writeOff += int64(len(data))
	return nil
}

func (q *browsePendingQueue) Pop() (physicalTreeEntry, bool, error) {
	if q.readOffset >= q.writeOff {
		return physicalTreeEntry{}, false, nil
	}
	if _, err := q.file.Seek(q.readOffset, io.SeekStart); err != nil {
		return physicalTreeEntry{}, false, err
	}
	line, err := bufio.NewReader(q.file).ReadBytes('\n')
	if err != nil {
		return physicalTreeEntry{}, false, err
	}
	q.readOffset += int64(len(line))
	var raw browsePendingEntry
	if err = json.Unmarshal(line[:len(line)-1], &raw); err != nil {
		return physicalTreeEntry{}, false, err
	}
	modified, err := time.Parse(time.RFC3339Nano, raw.MTime)
	if err != nil {
		return physicalTreeEntry{}, false, err
	}
	return physicalTreeEntry{Path: raw.Path, Rel: raw.Rel, Name: raw.Name, Type: raw.Type, Size: raw.Size, MTime: modified}, true, nil
}

func (q *browsePendingQueue) Close() error {
	if q == nil {
		return nil
	}
	var err error
	if q.file != nil {
		err = errors.Join(err, q.file.Close())
	}
	if q.path != "" {
		err = errors.Join(err, os.Remove(q.path))
	}
	return err
}

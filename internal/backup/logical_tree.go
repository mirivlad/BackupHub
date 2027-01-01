package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type physicalTreeEntry struct {
	Path  string
	Rel   string
	Name  string
	Type  string
	Size  uint64
	MTime time.Time
}

func encodeSnapshotRel(snap Snapshot, logicalRel string) (string, error) {
	return encodeLogicalRel(snap.NameEncoding, logicalRel)
}

func decodeSnapshotRel(snap Snapshot, physicalRel string) (string, bool, error) {
	return decodePhysicalRel(snap.NameEncoding, physicalRel)
}

// walkSnapshotDirectory streams only the direct children of one Restic
// directory; it never accumulates the directory listing in memory.
func walkSnapshotDirectory(ctx context.Context, repo *repository, snapshotID string, snap Snapshot, physicalDir string, visit func(physicalTreeEntry) error) (bool, error) {
	if physicalDir == "" {
		physicalDir = "."
	}
	absolute := filepath.ToSlash(filepath.Join(snap.Root, filepath.FromSlash(physicalDir)))
	repo.prepareResticLock(ctx)
	cmd := repo.command(ctx, nil, "ls", "--json", "--sort", "name", snapshotID, absolute)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	var stderr boundedOutput
	stderr.max = 2048
	cmd.Stderr = &stderr
	if err = cmd.Start(); err != nil {
		return false, err
	}
	decoded := json.NewDecoder(pipe)
	found := physicalDir == "."
	var parseErr, visitErr error
	for {
		if ctx.Err() != nil {
			parseErr = ctx.Err()
			break
		}
		var raw struct {
			StructType string    `json:"struct_type"`
			Path       string    `json:"path"`
			Name       string    `json:"name"`
			Type       string    `json:"type"`
			Size       uint64    `json:"size"`
			MTime      time.Time `json:"mtime"`
		}
		if err = decoded.Decode(&raw); errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			parseErr = fmt.Errorf("restic directory stream: %w", err)
			break
		}
		if raw.StructType != "node" {
			continue
		}
		rel, err := relativeTo(snap.Root, raw.Path)
		if err != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		if rel == physicalDir && raw.Type == "dir" {
			found = true
			continue
		}
		if rel == "." {
			continue
		}
		if physicalDir == "." {
			if path.Dir(rel) != "." {
				continue
			}
		} else if path.Dir(rel) != physicalDir {
			continue
		}
		if visitErr = visit(physicalTreeEntry{Path: raw.Path, Rel: rel, Name: raw.Name, Type: raw.Type, Size: raw.Size, MTime: raw.MTime}); visitErr != nil {
			break
		}
	}
	if parseErr != nil || visitErr != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if visitErr != nil {
		return false, visitErr
	}
	if parseErr != nil {
		return false, parseErr
	}
	if waitErr != nil {
		return false, resticLockError(fmt.Errorf("restic ls failed: %w: %s", waitErr, stderr.String()))
	}
	return found, nil
}

// walkResolvedLongPhysicalEntries streams every final file/directory reached
// through a synthetic chunk chain. Different long names may share a base64
// prefix and intermediate directories; branches are processed one at a time
// and never buffered as a whole.
func walkResolvedLongPhysicalEntries(ctx context.Context, repo *repository, snapshotID string, snap Snapshot, first physicalTreeEntry, visit func(physicalTreeEntry) error) error {
	component := path.Base(first.Rel)
	seq, total, _, synthetic, err := parseLongComponent(component)
	if err != nil || !synthetic || seq != 1 {
		return errors.New("invalid long-name chain start")
	}
	var walk func(current physicalTreeEntry, currentSeq, total int) error
	walk = func(current physicalTreeEntry, currentSeq, total int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if currentSeq == total {
			return visit(current)
		}
		if current.Type != "dir" {
			return errors.New("long-name intermediate component is not a directory")
		}
		count := 0
		_, err := walkSnapshotDirectory(ctx, repo, snapshotID, snap, current.Rel, func(child physicalTreeEntry) error {
			count++
			s, t, _, synthetic, err := parseLongComponent(path.Base(child.Rel))
			if err != nil || !synthetic || s != currentSeq+1 || t != total {
				return errors.New("broken long-name chunk chain")
			}
			return walk(child, s, total)
		})
		if err != nil {
			return err
		}
		if count == 0 {
			return errors.New("incomplete long-name chain without next chunk")
		}
		return nil
	}
	return walk(first, seq, total)
}

func collectEncodedSearchWalk(ctx context.Context, walk func(func(treeEntry) error) error, snap Snapshot, needle string, foldersOnly bool, collector *browsePageCollector) error {
	return walk(func(entry treeEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := relativeTo(snap.Root, entry.Path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		logical, complete, err := decodeSnapshotRel(snap, rel)
		if err != nil {
			return err
		}
		if !complete || logical == "." {
			return nil
		}
		if !strings.Contains(strings.ToLower(logical), needle) {
			return nil
		}
		kind := entry.Type
		if kind != "file" && kind != "dir" {
			kind = "other"
		}
		if foldersOnly && kind != "dir" {
			return nil
		}
		return collector.Add(ctx, File{Path: logical, Name: path.Base(logical), Type: kind, Size: entry.Size, Modified: entry.MTime})
	})
}

func collectEncodedSearch(ctx context.Context, repo *repository, snap Snapshot, needle string, foldersOnly bool, collector *browsePageCollector) error {
	return collectEncodedSearchWalk(ctx, func(visit func(treeEntry) error) error {
		return repo.walkTree(ctx, snap.ResticID, visit)
	}, snap, needle, foldersOnly, collector)
}

func (s *Service) browseEncodedSnapshot(ctx context.Context, snap Snapshot, repo *repository, dir, search string, offset, limit int, foldersOnly bool) (page BrowsePage, resultErr error) {
	page = BrowsePage{Files: []File{}, Offset: offset, Limit: limit, Search: search, Directory: dir}
	collector, err := newBrowsePageCollector(s.catalog.DataDir, offset, limit)
	if err != nil {
		return page, err
	}
	defer func() {
		if closeErr := collector.Close(); resultErr == nil && closeErr != nil {
			resultErr = closeErr
		}
	}()
	if search != "" {
		if err = collectEncodedSearch(ctx, repo, snap, strings.ToLower(search), foldersOnly, collector); err != nil {
			return page, err
		}
		files, hasMore, err := collector.Page(ctx)
		if err != nil {
			return page, err
		}
		page.Files, page.HasMore = files, hasMore
		return page, nil
	}
	physicalDir, err := encodeSnapshotRel(snap, dir)
	if err != nil {
		return page, ErrBrowseInvalidRequest
	}
	found, err := walkSnapshotDirectory(ctx, repo, snap.ResticID, snap, physicalDir, func(child physicalTreeEntry) error {
		process := func(final physicalTreeEntry) error {
			logical, complete, err := decodeSnapshotRel(snap, final.Rel)
			if err != nil || !complete {
				if err == nil {
					err = errors.New("incomplete long-name chain after resolution")
				}
				return err
			}
			if path.Dir(logical) != dir || logical == "." || logical == dir {
				return errors.New("decoded entry is outside the requested directory")
			}
			kind := final.Type
			if kind != "file" && kind != "dir" {
				kind = "other"
			}
			if foldersOnly && kind != "dir" {
				return nil
			}
			return collector.Add(ctx, File{Path: logical, Name: path.Base(logical), Type: kind, Size: final.Size, Modified: final.MTime})
		}
		_, complete, err := decodeSnapshotRel(snap, child.Rel)
		if err != nil {
			return err
		}
		if complete {
			return process(child)
		}
		return walkResolvedLongPhysicalEntries(ctx, repo, snap.ResticID, snap, child, process)
	})
	if err != nil {
		return page, err
	}
	if !found {
		return page, ErrBrowseDirectoryNotFound
	}
	files, hasMore, err := collector.Page(ctx)
	if err != nil {
		return page, err
	}
	page.Files, page.HasMore = files, hasMore
	return page, nil
}

func (s *Service) logicalFiles(snap Snapshot, entries []treeEntry) ([]File, error) {
	out := make([]File, 0, len(entries))
	for _, e := range entries {
		physical, err := relativeTo(snap.Root, e.Path)
		if err != nil || physical == "." {
			continue
		}
		physical = filepath.ToSlash(physical)
		logical, complete, err := decodeSnapshotRel(snap, physical)
		if err != nil {
			return nil, err
		}
		if !complete || logical == "." {
			continue
		}
		kind := e.Type
		if kind != "file" && kind != "dir" {
			kind = "other"
		}
		out = append(out, File{Path: logical, Name: path.Base(logical), Type: kind, Size: e.Size, Modified: e.MTime})
	}
	slices.SortFunc(out, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

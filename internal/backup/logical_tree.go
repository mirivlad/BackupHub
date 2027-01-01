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

// listSnapshotDirectory reads only the direct children of one Restic directory.
// It is used by the encoded-name browser, where every match must be inspected
// before logical sorting/pagination.
func listSnapshotDirectory(ctx context.Context, repo *repository, snapshotID string, snap Snapshot, physicalDir string) (bool, []physicalTreeEntry, error) {
	if physicalDir == "" {
		physicalDir = "."
	}
	absolute := filepath.ToSlash(filepath.Join(snap.Root, filepath.FromSlash(physicalDir)))
	repo.prepareResticLock(ctx)
	cmd := repo.command(ctx, nil, "ls", "--json", "--sort", "name", snapshotID, absolute)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return false, nil, err
	}
	var stderr boundedOutput
	stderr.max = 2048
	cmd.Stderr = &stderr
	if err = cmd.Start(); err != nil {
		return false, nil, err
	}
	decoded := json.NewDecoder(pipe)
	found := physicalDir == "."
	var entries []physicalTreeEntry
	var parseErr error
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
		entries = append(entries, physicalTreeEntry{Path: raw.Path, Rel: rel, Name: raw.Name, Type: raw.Type, Size: raw.Size, MTime: raw.MTime})
	}
	if parseErr != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if parseErr != nil {
		return false, nil, parseErr
	}
	if waitErr != nil {
		return false, nil, resticLockError(fmt.Errorf("restic ls failed: %w: %s", waitErr, stderr.String()))
	}
	return found, entries, nil
}

// resolveLongPhysicalEntries follows synthetic chunk chains until their final
// file/directory nodes. Different long names may share a base64 prefix and
// therefore share an intermediate synthetic directory; all branches must
// contain only the next expected chunk, and any deviation fails closed.
func resolveLongPhysicalEntries(ctx context.Context, repo *repository, snapshotID string, snap Snapshot, first physicalTreeEntry) ([]physicalTreeEntry, error) {
	component := path.Base(first.Rel)
	seq, total, _, synthetic, err := parseLongComponent(component)
	if err != nil || !synthetic || seq != 1 {
		return nil, errors.New("invalid long-name chain start")
	}
	var resolve func(current physicalTreeEntry, currentSeq, total int) ([]physicalTreeEntry, error)
	resolve = func(current physicalTreeEntry, currentSeq, total int) ([]physicalTreeEntry, error) {
		if currentSeq == total {
			return []physicalTreeEntry{current}, nil
		}
		if current.Type != "dir" {
			return nil, errors.New("long-name intermediate component is not a directory")
		}
		_, children, err := listSnapshotDirectory(ctx, repo, snapshotID, snap, current.Rel)
		if err != nil {
			return nil, err
		}
		if len(children) == 0 {
			return nil, errors.New("incomplete long-name chain without next chunk")
		}
		out := make([]physicalTreeEntry, 0, len(children))
		for _, child := range children {
			s, t, _, synthetic, err := parseLongComponent(path.Base(child.Rel))
			if err != nil || !synthetic || s != currentSeq+1 || t != total {
				return nil, errors.New("broken long-name chunk chain")
			}
			resolved, err := resolve(child, s, total)
			if err != nil {
				return nil, err
			}
			out = append(out, resolved...)
		}
		return out, nil
	}
	return resolve(first, seq, total)
}

func (s *Service) browseEncodedSnapshot(ctx context.Context, snap Snapshot, repo *repository, dir, search string, offset, limit int, foldersOnly bool) (BrowsePage, error) {
	page := BrowsePage{Files: []File{}, Offset: offset, Limit: limit, Search: search, Directory: dir}
	needle := strings.ToLower(search)
	if search != "" {
		matches := []File{}
		seen := map[string]bool{}
		err := repo.walkTree(ctx, snap.ResticID, func(entry treeEntry) error {
			rel, err := relativeTo(snap.Root, entry.Path)
			if err != nil {
				return nil
			}
			rel = filepath.ToSlash(rel)
			if rel == "." {
				return nil
			}
			if strings.ContainsRune(rel, '\uFFFD') {
				return errors.New("Restic вернул неоднозначное имя файла")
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
			if seen[logical] {
				return fmt.Errorf("duplicate logical path %q", logical)
			}
			seen[logical] = true
			matches = append(matches, File{Path: logical, Name: path.Base(logical), Type: kind, Size: entry.Size, Modified: entry.MTime})
			return nil
		})
		if err != nil {
			return page, err
		}
		slices.SortFunc(matches, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
		if offset < len(matches) {
			end := min(len(matches), offset+limit)
			page.Files = append(page.Files, matches[offset:end]...)
			page.HasMore = end < len(matches)
		}
		return page, nil
	}

	physicalDir, err := encodeSnapshotRel(snap, dir)
	if err != nil {
		return page, ErrBrowseInvalidRequest
	}
	found, children, err := listSnapshotDirectory(ctx, repo, snap.ResticID, snap, physicalDir)
	if err != nil {
		return page, err
	}
	if !found {
		return page, ErrBrowseDirectoryNotFound
	}
	entries := make([]File, 0, len(children))
	seen := map[string]bool{}
	for _, child := range children {
		finals := []physicalTreeEntry{child}
		if _, complete, err := decodeSnapshotRel(snap, child.Rel); err != nil {
			return page, err
		} else if !complete {
			finals, err = resolveLongPhysicalEntries(ctx, repo, snap.ResticID, snap, child)
			if err != nil {
				return page, err
			}
		}
		for _, final := range finals {
			logical, complete, err := decodeSnapshotRel(snap, final.Rel)
			if err != nil || !complete {
				if err == nil {
					err = errors.New("incomplete long-name chain after resolution")
				}
				return page, err
			}
			if path.Dir(logical) != dir || logical == "." || logical == dir {
				return page, errors.New("decoded entry is outside the requested directory")
			}
			if seen[logical] {
				return page, fmt.Errorf("duplicate logical path %q", logical)
			}
			seen[logical] = true
			kind := final.Type
			if kind != "file" && kind != "dir" {
				kind = "other"
			}
			if foldersOnly && kind != "dir" {
				continue
			}
			entries = append(entries, File{Path: logical, Name: path.Base(logical), Type: kind, Size: final.Size, Modified: final.MTime})
		}
	}
	slices.SortFunc(entries, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	if offset < len(entries) {
		end := min(len(entries), offset+limit)
		page.Files = append(page.Files, entries[offset:end]...)
		page.HasMore = end < len(entries)
	}
	return page, nil
}

func (s *Service) logicalFiles(snap Snapshot, entries []treeEntry) ([]File, error) {
	out := make([]File, 0, len(entries))
	seen := map[string]bool{}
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
		if seen[logical] {
			return nil, fmt.Errorf("duplicate logical snapshot path %q", logical)
		}
		seen[logical] = true
		kind := e.Type
		if kind != "file" && kind != "dir" {
			kind = "other"
		}
		out = append(out, File{Path: logical, Name: path.Base(logical), Type: kind, Size: e.Size, Modified: e.MTime})
	}
	slices.SortFunc(out, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

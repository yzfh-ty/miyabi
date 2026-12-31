package scan

import (
	"context"
	"errors"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/ppxb/miyabi/internal/codeid"
	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/pan"
)

// Resolve queued IDs again at execution time. A folder may have been moved
// out of this mount or deleted between the poll and the scan.
func (r *scanRun) eventDirectories(ctx context.Context) ([]Directory, error) {
	source := r.payload.Source.Directory
	folders := r.payload.Changes.Folders
	var dirs []Directory
	for _, id := range slices.Sorted(maps.Keys(folders)) {
		rel := ""
		if id != source.ID {
			info, err := drive.SourceInfo(ctx, r.session, id)
			if errors.Is(err, pan.ErrNotFound) || domain.IsKind(err, domain.KindNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if !info.IsDirectory || !safeComponent(info.Name) {
				return nil, drive.ErrSourceChanged
			}
			inside := source.ID == "0"
			covered := false
			for _, d := range info.Path {
				if d.ID == source.ID {
					inside = true
					continue
				}
				if !inside || d.ID == "0" {
					continue
				}
				if !safeComponent(d.Name) {
					return nil, drive.ErrSourceChanged
				}
				if folders[d.ID].Tree {
					covered = true
					break
				}
				rel = path.Join(rel, d.Name)
			}
			if covered {
				continue
			}
			if !inside {
				return nil, drive.ErrSourceChanged
			}
			rel = path.Join(rel, info.Name)
		}
		if !source.Prescraped {
			rel = path.Join(source.Path, rel)
		}
		dirs = append(dirs, Directory{ID: id, Path: rel, Shallow: !folders[id].Tree || id == source.ID})
	}
	return dirs, nil
}

// Snapshot the indexed IDs before committing the event cursor. A different
// directory may occupy this path by the time the worker claims the task.
func SnapshotRemovals(ctx context.Context, tx *ent.Tx, source domain.LibrarySource, root string, changes *domain.ScanChanges) error {
	if len(changes.RemovedDirs) == 0 && len(changes.Removed) == 0 {
		return nil
	}
	if changes.Removed == nil {
		changes.Removed = make(map[string]string)
	}
	for dir, dirID := range changes.RemovedDirs {
		if dir == "" || dir == "." || dir == "/" || dir == source.Directory.Path || !strings.HasPrefix(dir, strings.TrimSuffix(source.Directory.Path, "/")+"/") || path.Clean(dir) != dir {
			delete(changes.RemovedDirs, dir)
			continue
		}
		rows, err := tx.File.Query().Where(database.LibraryFiles(source), filesUnderDirectory(dir)).Select(file.FieldFileID, file.FieldParentID, file.FieldPath).All(ctx)
		if err != nil {
			return err
		}
		// An old folder and a replacement can temporarily share the same path.
		// In that case retire only the direct children with the confirmed ID.
		if slices.ContainsFunc(rows, func(row *ent.File) bool { return path.Dir(row.Path) == dir && row.ParentID != dirID }) {
			delete(changes.RemovedDirs, dir)
			continue
		}
		for _, row := range rows {
			changes.Removed[row.FileID] = row.Path
		}
	}
	if source.Directory.Prescraped {
		old, _, err := database.LoadSetting[importFiles](ctx, tx.Client(), manifestKey(source, root))
		if err != nil {
			return err
		}
		changes.RemovedExports = make(map[string]string)
		for name, entry := range old {
			if _, ok := changes.Removed[entry.ID]; ok {
				changes.RemovedExports[name] = entry.ID
				continue
			}
			if len(changes.RemovedDirs) == 0 {
				continue
			}
			for dir := path.Dir(path.Join(source.Directory.Path, name)); dir != "." && dir != "/" && dir != source.Directory.Path; dir = path.Dir(dir) {
				if changes.RemovedDirs[dir] != "" {
					changes.RemovedExports[name] = entry.ID
					break
				}
			}
		}
	}
	return nil
}

// Preserve other manifest entries. Also retire the old STRM name when a
// move, rename or new same-stem sibling changed the exported path.
func retainUnchanged(old, current importFiles, changes *domain.ScanChanges) {
	written := make(map[string]bool, len(current))
	for _, entry := range current {
		written[entry.ID] = true
	}
	for name, entry := range old {
		if _, ok := current[name]; !ok && !written[entry.ID] && changes.RemovedExports[name] != entry.ID {
			current[name] = entry
		}
	}
}

func stemOf(name string) string { return strings.ToLower(strings.TrimSuffix(name, path.Ext(name))) }

// Same-stem siblings must be named together. E.g. adding film.ts next to
// film.mp4 changes the exported STRM name for both files.
func changedEntries(entries []pan.File, ids map[string]bool) []pan.File {
	stems := make(map[string]bool)
	videos := 0
	for _, f := range entries {
		if f.IsDirectory {
			continue
		}
		if domain.IsVideo(f.Name) {
			videos++
		}
		if ids[f.ID] {
			stems[stemOf(f.Name)] = true
		}
	}
	return slices.DeleteFunc(entries, func(f pan.File) bool {
		if f.IsDirectory {
			return true
		}
		stem := stemOf(f.Name)
		if ids[f.ID] || stems[stem] {
			return false
		}
		if sidecarKind(f.Name) == "" {
			return true
		}
		if videos == 1 && len(stems) > 0 {
			return false
		}
		for i, sep := range stem {
			if (sep == '.' || sep == '-') && stems[stem[:i]] {
				return false
			}
		}
		return true
	})
}

// A standalone video needs only its current file info. In numbered movie
// folders a new part can change its siblings' identities, so use the existing
// directory grouping logic there and for batches with sidecars.
func (r *scanRun) indexSingleChange(ctx context.Context, dir Directory) (bool, error) {
	files := r.payload.Changes.Folders[dir.ID].Files
	if len(files) != 1 || codeid.Valid(codeid.Normalize(path.Base(dir.Path))) {
		return false, nil
	}
	id := slices.Collect(maps.Keys(files))[0]
	info, err := drive.SourceInfo(ctx, r.session, id)
	if errors.Is(err, pan.ErrNotFound) || domain.IsKind(err, domain.KindNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if info.IsDirectory || info.ParentID != dir.ID || r.seenVideos[id] {
		return true, nil
	}
	if !domain.IsVideo(info.Name) {
		return false, nil
	}
	r.seenVideos[id] = true
	r.payload.Scan.FilesScanned++
	r.payload.Scan.VideoFiles++
	return true, r.saveDirectoryVideos(ctx, dir.Path, []Video{IdentifyVideo(info.File)})
}

func (r *scanRun) rememberFolder(id, dir string) {
	if id == r.payload.Source.Directory.ID || r.payload.Source.Provider != drive.Provider115 {
		return
	}
	if r.folderPaths == nil {
		r.folderPaths = make(map[string]string)
	}
	r.folderPaths[id] = dir
}

func (r *scanRun) saveFolderPaths(ctx context.Context, tx *ent.Tx) error {
	changes := r.payload.Changes
	if len(r.folderPaths) == 0 && (changes == nil || len(changes.RemovedDirs) == 0) {
		return nil
	}
	key := database.FolderIndexKey(r.payload.Source)
	paths, _, err := database.LoadSetting[map[string]string](ctx, tx.Client(), key)
	if err != nil {
		return err
	}
	if paths == nil {
		paths = map[string]string{}
	}
	if changes != nil && len(changes.RemovedDirs) > 0 {
		maps.DeleteFunc(paths, func(id, dir string) bool {
			for d := dir; d != "/" && d != "."; d = path.Dir(d) {
				if removed := changes.RemovedDirs[d]; removed != "" {
					return d != dir || id == removed
				}
			}
			return false
		})
	}
	// Recreating a path with another ID invalidates the previous owner.
	seen := make(map[string]string, len(r.folderPaths))
	for id, dir := range r.folderPaths {
		seen[dir] = id
	}
	maps.DeleteFunc(paths, func(id, dir string) bool { return seen[dir] != "" && seen[dir] != id })
	maps.Copy(paths, r.folderPaths)
	return database.SaveSetting(ctx, tx.Client(), key, paths)
}
